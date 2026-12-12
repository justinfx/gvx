package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// gvx on Linux runs the sandbox on one of two backends. systrap works
// everywhere; KVM needs /dev/kvm on bare metal. Since v0.36 --backend=auto
// picks systrap on Linux, so KVM is only used when asked for.
const backendsWhat = "gvx on Linux can run a sandbox in two ways, called backends. Each is better at something:\n\n" +
	"• systrap (the default): works on any Linux machine, including VMs and render nodes without /dev/kvm. It starts quicker, and is the better one for walking a large directory tree.\n" +
	"• KVM: uses the CPU's virtualization support, so it needs /dev/kvm on a bare-metal machine. Each call the program makes into the kernel is cheaper, so it wins on jobs that make many of them: Python imports, builds, GPU training. It starts slower.\n\n" +
	"Computation itself runs at the CPU's full speed. What costs more in a sandbox is talking to the kernel: signals, timers, and touching lots of new memory. CPU-heavy jobs measured 1.0x to 1.5x the host (a Python loop about 1.0x on systrap and 1.4x on KVM), and jobs that allocate a lot of fresh memory pay more.\n\n" +
	"Pick one with --backend=systrap or --backend=kvm.\n\n" +
	"The demos where the backend makes a difference run both, so you can see which one suits your job. The others use the default, systrap."

// backends lists the backends usable here, systrap first.
func (e *Env) backends() []string {
	e.backendOnce.Do(func() {
		e.backendList = []string{"systrap"}
		if kvmUsable() {
			e.backendList = append(e.backendList, "kvm")
		}
	})
	return e.backendList
}

func kvmUsable() bool {
	if runtime.GOOS != "linux" || os.Getenv("GVX_DEMO_NO_KVM") != "" {
		return false
	}
	return unix.Access("/dev/kvm", unix.R_OK|unix.W_OK) == nil
}

// withBackend inserts --backend=b after the "run" in a rungvx command.
func withBackend(args []string, b string) []string {
	for i, a := range args {
		if a == "run" {
			r := append([]string{}, args[:i+1]...)
			r = append(r, "--backend="+b)
			return append(r, args[i+1:]...)
		}
	}
	return args
}

// kvmMissing explains, once per demo, why only systrap ran.
func (e *Env) kvmMissing(emit Emit) {
	if len(e.backends()) == 1 {
		emit(KindSay, "")
		emit(KindSay, "Only systrap ran: this machine has no usable /dev/kvm (a VM, or a host without KVM access), so the KVM backend is not available here.")
	}
}

func backendsStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "run", Title: "Two backends: systrap and KVM", Short: "Two backends",
		What: backendsWhat,
		Run: func(ctx context.Context, emit Emit) Result {
			var okb []string
			for _, b := range []string{"systrap", "kvm"} {
				if b == "kvm" && !kvmUsable() {
					emit(KindSay, "")
					emit(KindSay, "kvm: not available here (no read and write access to /dev/kvm).")
					continue
				}
				args := withBackend([]string{c.GVX, "run", "-net=none", c.Image, "sh", "-c", "echo running on " + b}, b)
				emit(KindSay, "")
				out, _ := e.Run(ctx, emit, true, args...)
				if strings.Contains(out, "running on "+b) {
					okb = append(okb, b)
				}
			}
			switch {
			case len(okb) == 2:
				return ok("both backends work on this machine. Demos where it matters run both.")
			case len(okb) == 1 && okb[0] == "systrap" && !kvmUsable():
				return ok("systrap works here; KVM needs /dev/kvm, which this machine does not offer. Demos run systrap only.")
			}
			return note("a backend failed to run (see above).")
		},
	}
}

// bTimes holds timings for the host and each backend.
type bTimes struct {
	host []time.Duration
	gvx  map[string][]time.Duration
}

// compareBackends times host and every backend, alternating, 3 rounds.
func (e *Env) compareBackends(ctx context.Context, emit Emit, host, gvx []string) (bTimes, bool) {
	t := bTimes{gvx: map[string][]time.Duration{}}
	bs := e.backends()
	emit(KindSay, "On the host:")
	emit(KindCmd, displayCommand(host, e.Cfg.EvalDir))
	for _, b := range bs {
		emit(KindSay, "In gvx, "+b+":")
		emit(KindCmd, displayCommand(withBackend(gvx, b), e.Cfg.EvalDir))
	}
	emit(KindSay, "")
	for i := 1; i <= 3; i++ {
		h, err := e.Time(ctx, host...)
		if err != nil {
			emit(KindOut, "host run failed: "+err.Error())
			return t, false
		}
		t.host = append(t.host, h)
		parts := []string{"host " + fmtDur(h)}
		for _, b := range bs {
			g, err := e.Time(ctx, withBackend(gvx, b)...)
			if err != nil {
				emit(KindOut, b+" run failed: "+err.Error())
				return t, false
			}
			t.gvx[b] = append(t.gvx[b], g)
			parts = append(parts, b+" "+fmtDur(g))
		}
		emit(KindOut, fmt.Sprintf("  round %d: %s", i, strings.Join(parts, ", ")))
	}
	e.kvmMissing(emit)
	return t, true
}

// backendVerdicts is one perfVerdict per backend, joined.
func backendVerdicts(what string, t bTimes, bs []string) string {
	var r []string
	for _, b := range bs {
		r = append(r, perfVerdict(b, t.host, t.gvx[b]))
	}
	return bullets(what+":", r)
}

// bullets puts one item per backend on its own line under lead, or keeps a
// single item on the lead's line.
func bullets(lead string, items []string) string {
	if len(items) == 1 {
		return lead + " " + items[0]
	}
	return lead + "\n• " + strings.Join(items, "\n• ")
}
