package main

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// fmtDur prints d as ms below two seconds, else as seconds.
func fmtDur(d time.Duration) string {
	if d < 2*time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2f s", d.Seconds())
}

func medianDur(ds []time.Duration) time.Duration {
	return time.Duration(median(ms(ds))) * time.Millisecond
}

// perfVerdict states a host-vs-gvx timing in absolute terms first.
func perfVerdict(what string, host, gvx []time.Duration) string {
	h, g := medianDur(host), medianDur(gvx)
	if h <= 0 {
		return fmt.Sprintf("%s: gvx %s.", what, fmtDur(g))
	}
	r := float64(g) / float64(h)
	if r < 1.1 {
		return fmt.Sprintf("%s: host %s, gvx %s (median), about the same.", what, fmtDur(h), fmtDur(g))
	}
	return fmt.Sprintf("%s: host %s, gvx %s (median), %.1fx, so %s more per run.", what, fmtDur(h), fmtDur(g), r, fmtDur(g-h))
}

func perfSteps(e *Env) []*Step {
	c := e.Cfg
	py, err := exec.LookPath("python3")
	if err != nil {
		return nil
	}
	pyPrefix := func() string {
		out, err := exec.Command(py, "-c", "import sys,os; print(os.path.realpath(sys.prefix))").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	inGVX := func(cmd ...string) []string {
		a := []string{c.GVX, "run", "-net=none"}
		extra := []string{filepath.Dir(py)}
		if p := pyPrefix(); p != "" {
			extra = append(extra, p)
		}
		a = append(a, e.HostEnv(extra...)...)
		return append(append(a, c.Image), cmd...)
	}
	module := func() string {
		for _, m := range []string{"torch", "numpy"} {
			if exec.Command(py, "-c", "import "+m).Run() == nil {
				return m
			}
		}
		return "json"
	}
	return []*Step{
		{
			Group: "perf", Title: "Performance: pure computation", Short: "Pure computation",
			What: "a CPU-bound Python loop, timed on the host and in gvx on each backend, 3 rounds alternating.\n\nThe sandbox does not emulate the CPU: the program's instructions run directly on it. Computation itself runs at the CPU's full speed. What costs more in a sandbox is talking to the kernel: signals, timers, and touching lots of new memory. CPU-heavy jobs measured 1.0x to 1.5x the host (a Python loop about 1.0x on systrap and 1.4x on KVM), and jobs that allocate a lot of fresh memory pay more.\n\nTime your own job on both backends to pick one.",
			Run: func(ctx context.Context, emit Emit) Result {
				code := "sum(i * i for i in range(30_000_000))"
				t, okv := e.compareBackends(ctx, emit, []string{py, "-c", code}, inGVX(py, "-c", code))
				if !okv {
					return note("a run failed (see above).")
				}
				return ok("%s", backendVerdicts("pure computation", t, e.backends()))
			},
		},
		{
			Group: "perf", Title: "Performance: starting many programs", Short: "Starting many programs",
			What: "a shell loop that starts 1000 tiny programs, timed on the host and in gvx on each backend.\n\nStarting a process is the sandbox's most expensive operation, so this is close to its worst case. Shell-script-heavy and build-tool-heavy jobs feel it most. KVM's cost per start is lower, but it starts the sandbox slower, so for short loops like this one the two backends come out close.\n\nEach gvx time includes starting the sandbox once, so the sandbox's startup is timed separately and taken out of the cost per program.",
			Run: func(ctx context.Context, emit Emit) Result {
				const n = 1000
				loop := fmt.Sprintf("i=0; while [ $i -lt %d ]; do /bin/true; i=$((i+1)); done", n)
				gvx := []string{c.GVX, "run", "-net=none", c.Image}
				t, okv := e.compareBackends(ctx, emit, []string{"sh", "-c", loop}, append(append([]string{}, gvx...), "sh", "-c", loop))
				if !okv {
					return note("a run failed (see above).")
				}
				var r []string
				for _, b := range e.backends() {
					var st []time.Duration
					for range 3 {
						d, err := e.Time(ctx, withBackend(append(append([]string{}, gvx...), "true"), b)...)
						if err != nil {
							return note("timing the %s startup failed: %v", b, err)
						}
						st = append(st, d)
					}
					per := (medianDur(t.gvx[b]) - medianDur(st) - medianDur(t.host)) / n
					emit(KindOut, fmt.Sprintf("  %s sandbox startup alone: %s (median of 3)", b, fmtDur(medianDur(st))))
					r = append(r, fmt.Sprintf("%s: host %s, gvx %s (median); without the %s sandbox startup, about %s extra per program started.",
						b, fmtDur(medianDur(t.host)), fmtDur(medianDur(t.gvx[b])), fmtDur(medianDur(st)), fmtMicro(per)))
				}
				return ok("%s", bullets(fmt.Sprintf("%d program starts:", n), r))
			},
		},
		{
			Group: "perf", Title: "Performance: loading Python packages from the network", Short: "Python imports",
			What: "importing a large Python package from the network tree, as a real job does at startup, on the host and in gvx on each backend.\n\nThat is thousands of small file lookups and reads over NFS, each passing through the sandbox's file layer. File-heavy work pays a moderate cost, once per job start.",
			Run: func(ctx context.Context, emit Emit) Result {
				m := module()
				code := "import " + m
				t, okv := e.compareBackends(ctx, emit, []string{py, "-c", code}, inGVX(py, "-c", code))
				if !okv {
					return note("a run failed (see above).")
				}
				return ok("%s", backendVerdicts("import "+m, t, e.backends()))
			},
		},
	}
}

func fmtMicro(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return fmt.Sprintf("%d µs", d.Microseconds())
}
