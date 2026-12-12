package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Result is the takeaway of one step. OK false marks an unexpected outcome.
type Result struct {
	OK   bool
	Text string
}

// noDockerText is what a Docker comparison says on a machine without Docker.
// That is a point for gvx, so it reads as a result, not a failure.
const noDockerText = "Docker is not provisioned on this machine, but you can still run containers with gvx: no Docker install, no daemon, no root needed."

// Step is one demo screen.
type Step struct {
	Group string
	Title string
	Short string // sidebar label; Title when empty
	What  string
	Run   func(ctx context.Context, emit Emit) Result
}

func ok(format string, a ...any) Result   { return Result{OK: true, Text: fmt.Sprintf(format, a...)} }
func note(format string, a ...any) Result { return Result{OK: false, Text: fmt.Sprintf(format, a...)} }

// haveDocker reports whether Docker comparisons can run: COMPARE_DOCKER is
// not 0, docker is on PATH, and its daemon answers. Checked once.
func haveDocker(cfg *Config) bool {
	cfg.dockerOnce.Do(func() {
		if !cfg.CompareDocker {
			return
		}
		if _, err := exec.LookPath("docker"); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cfg.docker = exec.CommandContext(ctx, "docker", "info").Run() == nil
	})
	return cfg.docker
}

func allSteps(e *Env) []*Step {
	c := e.Cfg
	gvx := func(a ...string) []string { return append([]string{c.GVX, "run", "-net=none"}, a...) }
	steps := []*Step{
		{
			Group: "run", Title: "Start a sandbox",
			What: "rungvx runs a container image like docker run, as your own user, with no daemon and no root.\n\nEach run boots a fresh gVisor kernel, which is why uname reports a gVisor kernel instead of the host's.",
			Run: func(ctx context.Context, emit Emit) Result {
				out, err := e.Run(ctx, emit, true, gvx(c.Image, "sh", "-c", `echo "hello from $(uname -sr), pid $$, user $(id -un)"`)...)
				if err != nil || !strings.Contains(out, "hello from") {
					return note("the sandbox did not start (see the output above).")
				}
				return ok("a sandbox started and ran a command, without root or a daemon.")
			},
		},
		{
			Group: "run", Title: "Startup time",
			What: "how long a whole run of 'true' takes, from launch to exit, 5 times each, on each gvx backend and in rootless Docker.\n\nShort tools and test steps pay this on every call.",
			Run: func(ctx context.Context, emit Emit) Result {
				var d []time.Duration
				g := map[string][]time.Duration{}
				for _, b := range e.backends() {
					args := withBackend(gvx(c.Image, "true"), b)
					emit(KindCmd, displayCommand(args, c.EvalDir))
					for range 5 {
						t, err := e.Time(ctx, args...)
						if err != nil {
							return note("a gvx run on %s failed: %v", b, err)
						}
						g[b] = append(g[b], t)
					}
					emit(KindOut, fmt.Sprintf("gvx %-8s %s", b+":", durs(g[b])))
					emit(KindSay, "")
				}
				if haveDocker(c) {
					dc := []string{"docker", "run", "--rm", "--pull=never", "--network", "none", c.Image, "true"}
					emit(KindCmd, displayCommand(dc, c.EvalDir))
					for range 5 {
						t, err := e.Time(ctx, dc...)
						if err != nil {
							d = nil
							emit(KindOut, "docker run failed: "+err.Error())
							break
						}
						d = append(d, t)
					}
					if d != nil {
						emit(KindOut, "docker: "+durs(d))
					}
				} else {
					emit(KindSay, "")
					emit(KindSay, noDockerText)
				}
				e.kvmMissing(emit)
				var r []string
				for _, b := range e.backends() {
					r = append(r, b+": "+startupVerdict(g[b], d))
				}
				return ok("%s", bullets("Startup:", r))
			},
		},
		{
			Group: "run", Title: "Nothing left running",
			What: "gvx has no background service. When the command exits, every gvx process is gone, so nothing sits idle on a shared workstation.",
			Run: func(ctx context.Context, emit Emit) Result {
				out, _ := e.Run(ctx, emit, true, "pgrep", "-u", strconv.Itoa(os.Getuid()), "-a", "-x", "rungvx|rungvx-ext|runsc|gvx")
				if strings.TrimSpace(out) == "" {
					emit(KindOut, "(no gvx processes)")
					return ok("no gvx processes remain after the runs.")
				}
				return note("gvx processes are still running (listed above).")
			},
		},
		{
			Group: "limits", Title: "CPU and memory limits",
			What: "--cpus and --memory are enforced by the sandbox itself, so they work for any user, even where the system does not hand out cgroup control.\n\nThe guest sees exactly what it was given, and is stopped when it goes past its memory.",
			Run: func(ctx context.Context, emit Emit) Result {
				out, _ := e.Run(ctx, emit, true, gvx("--cpus=2", "--memory=512m", c.Image, "sh", "-c", `echo "cpus: $(nproc)"; grep MemTotal /proc/meminfo`)...)
				seen := strings.Contains(out, "cpus: 2") && strings.Contains(out, "524288 kB")
				emit(KindSay, "")
				emit(KindSay, "Now try to use 1 GiB inside a 512 MiB sandbox:")
				out, _ = e.Run(ctx, emit, true, gvx("--memory=512m", c.Image, "sh", "-c", `head -c 1G /dev/zero | tail >/dev/null && echo "allocated (limit not enforced)" || echo "stopped at the limit"`)...)
				stopped := strings.Contains(out, "memory limit") || strings.Contains(out, "stopped at the limit")
				switch {
				case seen && stopped:
					return ok("the guest saw 2 CPUs and 512 MiB, and was stopped when it went past 512 MiB.")
				case stopped:
					return ok("the guest was stopped when it went past 512 MiB.")
				default:
					return note("the memory limit did not stop the 1 GiB allocation.")
				}
			},
		},
	}
	steps = append(steps[:3], append([]*Step{footprintStep(e)}, steps[3:]...)...)
	steps = append(steps[:1], append([]*Step{backendsStep(e)}, steps[1:]...)...)
	steps = append(steps, isolationStep(e))
	steps = append(steps, dockerStyleSteps(e)...)
	steps = append(steps, projectSteps(e, gvx)...)
	steps = append(steps, perfSteps(e)...)
	steps = append(steps, gpuSteps(e)...)
	steps = append(steps, ephSteps(e)...)
	return steps
}

// capFirst capitalizes the first letter, for a name that starts a sentence.
func capFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func durs(ds []time.Duration) string {
	s := make([]string, len(ds))
	for i, d := range ds {
		s[i] = strconv.FormatInt(d.Milliseconds(), 10)
	}
	return strings.Join(s, " ") + " ms"
}

func projectSteps(e *Env, gvx func(...string) []string) []*Step {
	c := e.Cfg
	if c.LinkfarmDir == "" {
		return nil
	}
	link := func() string {
		ents, err := os.ReadDir(c.LinkfarmDir)
		if err != nil {
			return ""
		}
		for _, d := range ents {
			p := filepath.Join(c.LinkfarmDir, d.Name())
			if t, err := os.Readlink(p); err == nil && strings.HasPrefix(t, "/") {
				return p
			}
		}
		return ""
	}
	host := e.HostEnv(c.LinkfarmDir)
	steps := []*Step{
		{
			Group: "project", Title: "You, inside the sandbox", Short: "You, inside the sandbox",
			What: "with --user=host the sandbox runs as you: same uid and every supplementary group.\n\nAccess to project trees comes from those groups, so this is what lets the sandbox read and write the same places you can.",
			Run: func(ctx context.Context, emit Emit) Result {
				hg := len(groups())
				emit(KindSay, fmt.Sprintf("On the host: uid %d (%s), %d groups", os.Getuid(), userName(), hg))
				out, _ := e.Run(ctx, emit, true, gvx(append(host, c.Image, "sh", "-c", `echo "In gvx:      uid $(id -u), $(id -G | wc -w) groups"`)...)...)
				var u, g int
				if _, err := fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(firstLine(out), "In gvx:")), "uid %d, %d groups", &u, &g); err == nil && u == os.Getuid() && g == hg {
					return ok("uid %d with all %d groups inside the sandbox, the same as on the host.", u, g)
				}
				return note("the sandbox identity differs from the host (see above).")
			},
		},
		{
			Group: "project", Title: capFirst(c.TreeName) + " looks the same in gvx", Short: capFirst(c.TreeName),
			What: capFirst(c.TreeName) + ", where projects and shots live, is a link farm under the hood: directories of absolute symlinks that point into automounted storage, with access granted through your Unix groups.\n\nA container only sees what is bind-mounted, so in Docker the absolute links point at nothing unless every storage area is mounted too. gvx runs as you, shows the links as they are and follows them, automounts included.\n\nThe same listing runs on the host and in gvx and must match line for line, including places you cannot read on the host either. Owners print as numbers so both sides compare the same.",
			Run: func(ctx context.Context, emit Emit) Result {
				l := link()
				if l == "" {
					return note("no absolute symlink directly in %s.", c.LinkfarmDir)
				}
				script := fmt.Sprintf("ls -ln --time-style=+%%s %s 2>&1 | grep -v '^total ' | head -6; echo; echo %s '->' $(readlink %s); ls %s/ 2>&1 | head -5",
					shellQuote(c.LinkfarmDir), shellQuote(l), shellQuote(l), shellQuote(l))
				hostOut, _ := e.Run(ctx, emit, false, "sh", "-c", script)
				out, err := e.Run(ctx, emit, true, gvx(append(host, c.Image, "sh", "-c", script)...)...)
				if err != nil {
					return note("the listing failed in gvx (see above).")
				}
				if h, g, same := firstDiff(hostOut, out); !same {
					emit(KindSay, "")
					emit(KindSay, "First difference:")
					emit(KindOut, "  host: "+h)
					emit(KindOut, "  gvx:  "+g)
					return note("the listing in gvx differs from the host (see above).")
				}
				return ok("%s looks exactly as it does on the host: the same entries, owners and links, and the links resolve into automounted storage.", capFirst(c.TreeName))
			},
		},
	}
	if c.GroupDir != "" {
		steps = append(steps, &Step{
			Group: "project", Title: "Job output in a shared group directory", Short: "Job output to a team dir",
			What: "a job in the sandbox writes its output into a shared team directory that you can only write through a group.\n\nChecked from the host, the file should be yours, in the team's group, with your umask, so colleagues can use it straight away.",
			Run: func(ctx context.Context, emit Emit) Result {
				gd, err := groupDir(e)
				if err != nil {
					return note("%v", err)
				}
				gname := groupOf(gd)
				hn, _ := os.Hostname()
				hn, _, _ = strings.Cut(hn, ".")
				f := filepath.Join(gd, fmt.Sprintf("gvx-demo-%s-%s-%d.txt", userName(), hn, os.Getpid()))
				e.RemoveLater(f)
				_ = os.Remove(f)
				args := append(append([]string{}, host...), "--umask", "host", "--mount", "type=bind,src="+gd+",dst="+gd+",perms=host,symlinks=host")
				_, _ = e.Run(ctx, emit, true, gvx(append(args, c.Image, "sh", "-c", "echo written in gvx >"+shellQuote(f)+" && echo ok")...)...)
				emit(KindSay, "")
				emit(KindSay, "From the host:")
				_, _ = e.Run(ctx, emit, true, "stat", "-c", "%A %U:%G %n", f)
				got := ownerOf(f)
				if got == userName()+":"+gname {
					return ok("the job's output was written as %s, ready for the team.", got)
				}
				return note("the file is %s, expected %s:%s.", orDash(got), userName(), gname)
			},
		})
	}
	steps = append(steps, &Step{
		Group: "project", Title: "Compare: " + c.TreeName + " in rootless Docker", Short: "Docker comparison",
		What: "rootless Docker with every storage area mounted read only, the most it can do for " + c.TreeName + ".\n\nThe links resolve now, and file access still works through your groups. But inside the container you are root, and every owner and group it cannot map shows as nobody (65534). Anything that checks who you are or who owns a file sees the wrong answer.\n\ngvx shows your real uid, groups and owners.",
		Run: func(ctx context.Context, emit Emit) Result {
			if !haveDocker(c) {
				return ok("%s", noDockerText)
			}
			dv := []string{"docker", "run", "--rm", "--pull=never", "--network", "none"}
			roots := c.MountRoots
			if len(roots) == 0 {
				roots = []string{c.LinkfarmDir}
			}
			for _, r := range roots {
				dv = append(dv, "-v", r+":"+r+":ro")
			}
			out, err := e.Run(ctx, emit, true, append(dv, c.Image, "sh", "-c", "id; ls -ln "+shellQuote(c.LinkfarmDir)+" | head -4")...)
			if err != nil {
				return note("the Docker run failed (see above).")
			}
			if strings.Contains(out, "uid=0") && strings.Contains(out, "65534") {
				return ok("Docker reaches %s once every storage area is mounted, but inside it you are root and the owners show as nobody (65534). In gvx you are you, and the owners are real.", c.TreeName)
			}
			return ok("Docker reaches %s once every storage area is mounted (compare the identity and owners above with gvx).", c.TreeName)
		},
	})
	return steps
}

func groupDir(e *Env) (string, error) {
	if e.GroupDirReal != "" {
		return e.GroupDirReal, nil
	}
	gd, err := filepath.EvalSymlinks(e.Cfg.GroupDir)
	if err != nil {
		return "", fmt.Errorf("GROUP_DIR: %w", err)
	}
	if err := checkWritable(gd, e.Cfg.NoWritePrefix); err != nil {
		return "", err
	}
	if e.Cfg.NoWritePrefix == "" {
		return "", errors.New("set NO_WRITE_PREFIX in site.env")
	}
	e.GroupDirReal = gd
	return gd, nil
}

func groups() []string {
	out, err := exec.Command("id", "-G").Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func groupOf(p string) string {
	out, err := exec.Command("stat", "-c", "%G", p).Output()
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(out))
}

func ownerOf(p string) string {
	out, err := exec.Command("stat", "-c", "%U:%G", p).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func orDash(s string) string {
	if s == "" {
		return "missing"
	}
	return s
}

// firstDiff compares two outputs line by line and returns the first lines
// that differ, or same=true.
func firstDiff(a, b string) (la, lb string, same bool) {
	x := strings.Split(strings.TrimRight(a, "\n"), "\n")
	y := strings.Split(strings.TrimRight(b, "\n"), "\n")
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q string
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			return p, q, false
		}
	}
	return "", "", true
}
