package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Start runs args in the background in its own process group. Cancelling
// ctx, or calling the returned stop, kills the whole group.
func (e *Env) Start(ctx context.Context, args ...string) (stop func(), pid int, err error) {
	args = e.withCache(args)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stop = func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
	return stop, cmd.Process.Pid, nil
}

// sleepCtx waits d or until ctx ends, and reports whether ctx is still live.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// groupPIDs lists the processes whose process group is pgid.
func groupPIDs(pgid int) []int {
	ents, _ := os.ReadDir("/proc")
	var pids []int
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", d.Name(), "stat"))
		if err != nil {
			continue
		}
		// Fields after the command name, which ends with the last ")".
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(f) > 2 && f[2] == strconv.Itoa(pgid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// pssKiB sums the proportional set size of pids, in KiB.
func pssKiB(pids []int) int {
	t := 0
	for _, p := range pids {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", p))
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 2 && f[0] == "Pss:" {
				v, _ := strconv.Atoi(f[1])
				t += v
			}
		}
	}
	return t
}

func dockerDaemonPIDs() []int {
	out, _ := exec.Command("pgrep", "-u", strconv.Itoa(os.Getuid()), "-x", "dockerd|containerd|rootlesskit|slirp4netns").Output()
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		if p, err := strconv.Atoi(f); err == nil {
			pids = append(pids, p)
		}
	}
	return pids
}

func mib(kib int) string { return fmt.Sprintf("%.0f MiB", float64(kib)/1024) }

func footprintStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "run", Title: "Memory footprint", Short: "Memory footprint",
		What: "the memory an idle sandbox really uses, measured while it sleeps (PSS, which splits shared libraries fairly).\n\ngvx only uses memory while a sandbox runs. Rootless Docker keeps its daemons in memory all the time, whether or not a container runs.",
		Run: func(ctx context.Context, emit Emit) Result {
			args := []string{c.GVX, "run", "-net=none", c.Image, "sleep", "30"}
			emit(KindCmd, displayCommand(args, c.EvalDir)+"   (in the background)")
			stop, pid, err := e.Start(ctx, args...)
			if err != nil {
				return note("could not start the sandbox: %v", err)
			}
			defer stop()
			if !sleepCtx(ctx, 3*time.Second) {
				return note("stopped.")
			}
			pids := groupPIDs(pid)
			g := pssKiB(pids)
			emit(KindOut, fmt.Sprintf("gvx sandbox, sleeping:   %s in %d processes", mib(g), len(pids)))
			if g == 0 {
				return note("could not read the sandbox's memory.")
			}
			if haveDocker(c) {
				dp := dockerDaemonPIDs()
				d := pssKiB(dp)
				emit(KindOut, fmt.Sprintf("Docker daemons, always:  %s in %d processes (no container running)", mib(d), len(dp)))
				if d > 0 {
					return ok("an idle gvx sandbox uses %s, and only while it runs; rootless Docker's daemons hold %s all the time.", mib(g), mib(d))
				}
			}
			if !haveDocker(c) {
				emit(KindSay, "")
				emit(KindSay, noDockerText)
			}
			return ok("an idle gvx sandbox uses %s, and only while it runs.", mib(g))
		},
	}
}

func isolationStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "isolation", Title: "What the sandbox cannot see or touch", Short: "What it cannot touch",
		What: "a sandbox is only useful if it keeps things out. Inside one:\n\n• no host processes\n• no home directory\n• a read-only mount really is read only\n• with -net=none, no network at all\n\nThe default network is NAT: outbound only, and nothing reaches in unless you publish a port.",
		Run: func(ctx context.Context, emit Emit) Result {
			dir, err := e.Scratch()
			if err != nil {
				return note("%v", err)
			}
			ro := filepath.Join(dir, "readonly")
			if err := os.MkdirAll(ro, 0o755); err != nil {
				return note("%v", err)
			}
			home, _ := os.UserHomeDir()
			hostProcs := len(procPIDs())
			emit(KindSay, fmt.Sprintf("On the host you can see %d processes.", hostProcs))
			script := `echo "processes visible: $(ls /proc | grep -c '^[0-9]')"
ls -d ` + shellQuote(home) + ` 2>&1 | sed 's/^/home: /'
touch /ro/new-file 2>&1 | sed 's/^/write to a read-only mount: /'
if timeout 3 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null; then echo "network: reachable"; else echo "network: none"; fi`
			out, _ := e.Run(ctx, emit, true, c.GVX, "run", "-net=none", "-v", ro+":/ro:ro", c.Image, "sh", "-c", script)
			var bad []string
			if n := atoiAfter(out, "processes visible: "); n < 0 || n >= hostProcs || n > 20 {
				bad = append(bad, "processes")
			}
			if !strings.Contains(out, "No such file") {
				bad = append(bad, "home directory")
			}
			if !strings.Contains(out, "Read-only") && !strings.Contains(out, "Permission denied") {
				bad = append(bad, "read-only mount")
			}
			if !strings.Contains(out, "network: none") {
				bad = append(bad, "network")
			}
			if len(bad) > 0 {
				return note("unexpected result for: %s (see above).", strings.Join(bad, ", "))
			}
			return ok("the sandbox saw only its own %d processes (the host has %d), no home directory, could not write a read-only mount, and had no network.", atoiAfter(out, "processes visible: "), hostProcs)
		},
	}
}

func procPIDs() []string {
	ents, _ := os.ReadDir("/proc")
	var r []string
	for _, d := range ents {
		if _, err := strconv.Atoi(d.Name()); err == nil {
			r = append(r, d.Name())
		}
	}
	return r
}

// atoiAfter returns the number that follows prefix in s, or -1.
func atoiAfter(s, prefix string) int {
	i := strings.Index(s, prefix)
	if i < 0 {
		return -1
	}
	f := strings.Fields(s[i+len(prefix):])
	if len(f) == 0 {
		return -1
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return -1
	}
	return n
}

func dockerStyleSteps(e *Env) []*Step {
	c := e.Cfg
	return []*Step{
		{
			Group: "docker", Title: "The docker run flags you know", Short: "Familiar flags",
			What: "rungvx takes the same everyday flags as docker run:\n\n• -e for environment\n• -v for a host directory\n• --tmpfs for scratch space in memory\n\nFiles written to a -v directory appear on the host.",
			Run: func(ctx context.Context, emit Emit) Result {
				dir, err := e.Scratch()
				if err != nil {
					return note("%v", err)
				}
				data := filepath.Join(dir, "data")
				if err := os.MkdirAll(data, 0o755); err != nil {
					return note("%v", err)
				}
				_, _ = e.Run(ctx, emit, true, c.GVX, "run", "-net=none", "-e", "GREETING=hello from the sandbox", "-v", data+":/data", "--tmpfs", "/scratch", c.Image,
					"sh", "-c", `echo "$GREETING" | tee /data/out.txt; df -h /scratch | tail -1`)
				emit(KindSay, "")
				emit(KindSay, "From the host:")
				out, _ := e.Run(ctx, emit, true, "cat", filepath.Join(data, "out.txt"))
				if strings.Contains(out, "hello from the sandbox") {
					return ok("-e, -v and --tmpfs work as in docker run, and the file written to -v is on the host.")
				}
				return note("the file written to the -v directory is not on the host.")
			},
		},
		{
			Group: "docker", Title: "Publish a port", Short: "Publish a port",
			What: "a web server in the sandbox, published to the host with -p, like docker run -p.\n\nThe host reaches it on 127.0.0.1 and nothing else can. The sandbox's own network is NAT (outbound only).",
			Run: func(ctx context.Context, emit Emit) Result {
				port, err := freePort()
				if err != nil {
					return note("no free port: %v", err)
				}
				args := []string{c.GVX, "run", "-p", fmt.Sprintf("127.0.0.1:%d:8000", port), c.Image,
					"sh", "-c", "cd /etc && exec python3 -m http.server 8000"}
				emit(KindCmd, displayCommand(args, c.EvalDir)+"   (in the background)")
				stop, _, err := e.Start(ctx, args...)
				if err != nil {
					return note("could not start the sandbox: %v", err)
				}
				defer stop()
				url := fmt.Sprintf("http://127.0.0.1:%d/hostname", port)
				emit(KindCmd, "$ curl "+url)
				cl := &http.Client{Timeout: 2 * time.Second}
				deadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(deadline) {
					if !sleepCtx(ctx, 500*time.Millisecond) {
						return note("stopped.")
					}
					resp, err := cl.Get(url)
					if err != nil {
						continue
					}
					body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
					resp.Body.Close()
					emit(KindOut, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
					if resp.StatusCode == 200 {
						return ok("a server in the sandbox answered on 127.0.0.1:%d through -p (it served the sandbox's /etc/hostname).", port)
					}
					return note("the server answered with HTTP %d.", resp.StatusCode)
				}
				return note("nothing answered on 127.0.0.1:%d within 20 s (does the image have python3?).", port)
			},
		},
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
