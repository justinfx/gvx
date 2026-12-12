package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

const gpuScript = `
import time, torch
n = torch.cuda.device_count()
for i in range(n):
    p = torch.cuda.get_device_properties(i)
    print(f"  gpu{i}: {p.name}, {p.total_memory / 2**30:.0f} GiB")
a = torch.randn(8192, 8192, device="cuda", dtype=torch.float16)
b = torch.randn(8192, 8192, device="cuda", dtype=torch.float16)
for _ in range(3):
    a @ b
torch.cuda.synchronize()
t, k = time.perf_counter(), 20
for _ in range(k):
    a @ b
torch.cuda.synchronize()
s = time.perf_counter() - t
print(f"  fp16 matmul: {2 * 8192**3 * k / s / 1e12:.1f} TFLOPS")
`

// gpuRig is what the GPU steps share: the script, the python to run it, and
// the rungvx arguments that bring the GPU and the host environment in.
type gpuRig struct {
	once   sync.Once
	err    error
	py     string
	script string
	args   []string // rungvx run arguments before the image
	host   float64  // TFLOPS of the baseline run
	abiMsg string   // set when the demo picked the nvproxy ABI itself
}

// sameABI maps host drivers that this nvproxy build does not list yet to a
// listed release with the same ABI (gVisor nvidia_driver_differ found no
// change). 570.211.01 is registered upstream in gvisor/gvisor#18329; drop the
// entry once that is vendored.
var sameABI = map[string]string{
	"570.211.01": "570.195.03",
}

func hostDriver() string {
	out, err := exec.Command("nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(firstLine(string(out)))
}

func (g *gpuRig) setup(e *Env) error {
	g.once.Do(func() { g.err = g.build(e) })
	return g.err
}

func (g *gpuRig) build(e *Env) error {
	c := e.Cfg
	if _, err := os.Stat(c.GVXGPU); err != nil {
		return fmt.Errorf("%s missing (eval/build.sh builds it from gpu-ext)", c.GVXGPU)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		return errors.New("no python3 on PATH: start gvx-demo from a shell with torch set up")
	}
	out, err := exec.Command(py, "-c", `import sys,os,torch
assert torch.cuda.is_available()
print(os.path.realpath(sys.prefix)); print(os.path.realpath(os.path.dirname(os.path.dirname(torch.__file__))))`).Output()
	if err != nil {
		return errors.New("python3 here has no torch with CUDA: start gvx-demo from a shell with torch set up")
	}
	dirs := strings.Fields(string(out))
	dir, err := e.Scratch()
	if err != nil {
		return err
	}
	g.script = filepath.Join(dir, "gpu.py")
	if err := os.WriteFile(g.script, []byte(gpuScript), 0o644); err != nil {
		return err
	}
	g.py = py
	os.Setenv("GVX_GPU_ALLOW_LANDLOCK_V4", envOr("GVX_GPU_ALLOW_LANDLOCK_V4", "1"))
	a := []string{c.GVXGPU, "run", "--gpus=all"}
	abi := c.ABIVersion
	if abi == "" {
		if drv := hostDriver(); sameABI[drv] != "" {
			abi = sameABI[drv]
			g.abiMsg = fmt.Sprintf("Driver %s is not in this nvproxy build yet; using the %s ABI, which is the same.", drv, abi)
		}
	}
	if abi != "" {
		a = append(a, "--gpu-driver-version="+abi)
	}
	a = append(a, e.HostEnv(append(dirs, filepath.Dir(py))...)...)
	a = append(a, driverMounts()...)
	g.args = a
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// driverMounts binds the host driver's user-space files into the guest.
func driverMounts() []string {
	var v []string
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			v = append(v, "-v", r+":/usr/bin/nvidia-smi:ro")
		}
	}
	out, _ := exec.Command("ldconfig", "-p").Output()
	for _, lib := range []string{"libcuda.so.1", "libnvidia-ml.so.1", "libnvidia-ptxjitcompiler.so.1", "libnvidia-nvvm.so.4"} {
		for _, l := range strings.Split(string(out), "\n") {
			f := strings.Fields(l)
			if len(f) > 0 && f[0] == lib && strings.Contains(l, "x86-64") {
				if r, err := filepath.EvalSymlinks(f[len(f)-1]); err == nil {
					v = append(v, "-v", r+":/usr/lib/x86_64-linux-gnu/"+lib+":ro")
				}
				break
			}
		}
	}
	return v
}

func gpuSteps(e *Env) []*Step {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil
	}
	c := e.Cfg
	g := &gpuRig{}
	inGVX := func(extra ...string) []string {
		a := append(append([]string{}, g.args...), "-v", g.script+":/opt/gpu.py:ro", c.Image)
		return append(a, extra...)
	}
	return []*Step{
		{
			Group: "gpu", Title: "GPU: a baseline on the host", Short: "Host baseline",
			What: "a large half-precision matrix multiply with PyTorch, run directly on the host first, to get a number to compare against.",
			Run: func(ctx context.Context, emit Emit) Result {
				if err := g.setup(e); err != nil {
					return note("%v", err)
				}
				emit(KindSay, "driver "+hostDriver())
				if g.abiMsg != "" {
					emit(KindSay, g.abiMsg)
				}
				out, _ := e.Run(ctx, emit, true, g.py, g.script)
				v, okv := parseTFLOPS(out)
				if !okv {
					return note("the host run did not finish (see above).")
				}
				g.host = v
				return ok("the host does %.1f TFLOPS.", v)
			},
		},
		{
			Group: "gpu", Title: "GPU: the same work inside gvx", Short: "Same work in gvx",
			What: "the same script, with your own python and torch from the network tree, inside the sandbox.\n\nThe GPU is reached through nvproxy, which checks every driver call instead of handing the sandbox the raw device. Once work reaches the card, it runs as it does on the host.\n\nGPU speed moves a few percent between runs, so 3 more rounds alternate the host and each gvx backend, and the result compares medians. A long, GPU-bound job like this one runs at the same speed on either backend; KVM helps jobs that make many small driver calls or start up often.",
			Run: func(ctx context.Context, emit Emit) Result {
				if err := g.setup(e); err != nil {
					return note("%v", err)
				}
				out, _ := e.Run(ctx, emit, true, withBackend(inGVX(g.py, "/opt/gpu.py"), "systrap")...)
				gv, okv := parseTFLOPS(out)
				if !okv {
					return note("the GPU run in gvx did not finish (see the error above).")
				}
				bs := e.backends()
				hs := []float64{}
				gs := map[string][]float64{"systrap": {gv}}
				if g.host > 0 {
					hs = append(hs, g.host)
				}
				emit(KindSay, "")
				emit(KindSay, fmt.Sprintf("3 more rounds, alternating the host and gvx on %s:", strings.Join(bs, " and ")))
				quiet := func(LineKind, string) {}
				var failed []string
				names := append([]string{"host"}, bs...)
				for i := 1; i <= 3; i++ {
					var parts, why []string
					for j, name := range names {
						emit(KindStatus, fmt.Sprintf("  round %d of 3: %s%s running (%d of %d)...", i, strings.Join(append(append([]string{}, parts...), ""), ", "), name, j+1, len(names)))
						var out string
						if name == "host" {
							out, _ = e.Run(ctx, quiet, false, g.py, g.script)
						} else {
							out, _ = e.Run(ctx, quiet, false, withBackend(inGVX(g.py, "/opt/gpu.py"), name)...)
						}
						if ctx.Err() != nil {
							return note("stopped.")
						}
						v, okv := parseTFLOPS(out)
						parts = append(parts, name+" "+fmtOpt(v, okv))
						switch {
						case !okv:
							why = append(why, fmt.Sprintf("    %s did not finish: %s", name, lastLine(out)))
							failed = append(failed, fmt.Sprintf("%s in round %d", name, i))
						case name == "host":
							hs = append(hs, v)
						default:
							gs[name] = append(gs[name], v)
						}
					}
					emit(KindOut, fmt.Sprintf("  round %d: %s TFLOPS", i, strings.Join(parts, ", ")))
					for _, w := range why {
						emit(KindOut, w)
					}
				}
				e.kvmMissing(emit)
				if len(hs) == 0 {
					return note("no host runs finished to compare with.")
				}
				var r []string
				for _, b := range bs {
					if len(gs[b]) == 0 {
						r = append(r, "on "+b+", no run finished.")
						continue
					}
					r = append(r, "On "+b+", "+gpuVerdict(hs, gs[b]))
				}
				if len(failed) > 0 {
					return note("%s did not finish (the reason is above). %s", capFirst(strings.Join(failed, ", ")), strings.Join(r, " "))
				}
				return ok("%s", strings.Join(r, " "))
			},
		},
		{
			Group: "gpu", Title: "GPU: still a sandbox", Short: "Still a sandbox",
			What: "the GPU sandbox only sees what was mounted into it. Your home directory, with its SSH keys and tokens, is not there.",
			Run: func(ctx context.Context, emit Emit) Result {
				if err := g.setup(e); err != nil {
					return note("%v", err)
				}
				home, _ := os.UserHomeDir()
				ssh := filepath.Join(home, ".ssh")
				out, _ := e.Run(ctx, emit, true, inGVX("sh", "-c", "ls -d "+shellQuote(ssh)+" 2>&1 || true")...)
				if strings.Contains(out, "No such file") {
					return ok("%s is not visible inside the GPU sandbox.", ssh)
				}
				return note("the %s check did not give the expected answer (see above).", ssh)
			},
		},
	}
}

func fmtOpt(v float64, ok bool) string {
	if !ok {
		return "?"
	}
	return fmt.Sprintf("%.1f", v)
}

// lastLine is the last non-empty line of out, or a placeholder.
func lastLine(out string) string {
	ls := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(ls) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(ls[i]); l != "" {
			return l
		}
	}
	return "no output"
}
