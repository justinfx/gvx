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

// compare times host and gvx alternately, 3 rounds each.
func (e *Env) compare(ctx context.Context, emit Emit, host, gvx []string) (hs, gs []time.Duration, ok bool) {
	emit(KindSay, "On the host:")
	emit(KindCmd, displayCommand(host, e.Cfg.EvalDir))
	emit(KindSay, "In gvx:")
	emit(KindCmd, displayCommand(gvx, e.Cfg.EvalDir))
	emit(KindSay, "")
	for i := 1; i <= 3; i++ {
		h, err := e.Time(ctx, host...)
		if err != nil {
			emit(KindOut, "host run failed: "+err.Error())
			return nil, nil, false
		}
		g, err := e.Time(ctx, gvx...)
		if err != nil {
			emit(KindOut, "gvx run failed: "+err.Error())
			return nil, nil, false
		}
		emit(KindOut, fmt.Sprintf("  round %d: host %s, gvx %s", i, fmtDur(h), fmtDur(g)))
		hs, gs = append(hs, h), append(gs, g)
	}
	return hs, gs, true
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
			What: "a CPU-bound Python loop, timed on the host and in gvx, 3 rounds alternating.\n\nThe sandbox does not emulate the CPU: the program's instructions run directly on it, so the computation runs at full speed. The small gap is a fixed cost per run (starting the sandbox and Python), not a percentage, so long jobs barely notice it.",
			Run: func(ctx context.Context, emit Emit) Result {
				code := "sum(i * i for i in range(30_000_000))"
				hs, gs, okv := e.compare(ctx, emit, []string{py, "-c", code}, inGVX(py, "-c", code))
				if !okv {
					return note("a run failed (see above).")
				}
				return ok("%s", perfVerdict("pure computation", hs, gs))
			},
		},
		{
			Group: "perf", Title: "Performance: starting many programs", Short: "Starting many programs",
			What: "a shell loop that starts 300 tiny programs, timed on the host and in gvx.\n\nStarting a process is the sandbox's most expensive operation, so this is close to its worst case. Shell-script-heavy and build-tool-heavy jobs feel it most.\n\nThe gvx time includes starting the sandbox itself.",
			Run: func(ctx context.Context, emit Emit) Result {
				loop := "i=0; while [ $i -lt 300 ]; do /bin/true; i=$((i+1)); done"
				hs, gs, okv := e.compare(ctx, emit, []string{"sh", "-c", loop}, []string{c.GVX, "run", "-net=none", c.Image, "sh", "-c", loop})
				if !okv {
					return note("a run failed (see above).")
				}
				per := (medianDur(gs) - medianDur(hs)) / 300
				return ok("%s That is about %s extra per program started.", perfVerdict("300 program starts", hs, gs), fmtMicro(per))
			},
		},
		{
			Group: "perf", Title: "Performance: loading Python packages from the network", Short: "Python imports",
			What: "importing a large Python package from the network tree, as a real job does at startup.\n\nThat is thousands of small file lookups and reads over NFS, each passing through the sandbox's file layer. File-heavy work pays a moderate cost, once per job start.",
			Run: func(ctx context.Context, emit Emit) Result {
				m := module()
				code := "import " + m
				hs, gs, okv := e.compare(ctx, emit, []string{py, "-c", code}, inGVX(py, "-c", code))
				if !okv {
					return note("a run failed (see above).")
				}
				return ok("%s", perfVerdict("import "+m, hs, gs))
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
