package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ephRun is what one run of the ephemeral testing job saw.
type ephRun struct {
	took    time.Duration
	entries int // entries in the project directory before the job wrote
	ids     ephIDs
	shim    string // where the shim tool resolved, "" when not checked
}

// ephIDs is what the job reported about its groups.
type ephIDs struct {
	groups, nobody int    // supplementary groups, and how many show as 65534
	fileGid        string // group of the new marker
	primary        int
	ok             bool
}

// ephInner is the job both sandboxes run: count what is in the project
// directory, write a marker into it and a file into the working directory.
// Lines meant for the demo start with "demo: ", so a noisy launcher can be
// filtered out.
const ephInner = `T=$1; M=$2
echo "demo: $T has $(ls -A "$T" 2>/dev/null | wc -l) entries: $(ls "$T" 2>/dev/null | head -4 | tr '\n' ' ')"
if touch "$T/$M" 2>/dev/null; then echo "demo: wrote $T/$M"; else echo "demo: could not write $T/$M"; fi
echo kept >"$M.txt" && echo "demo: wrote $M.txt in the working directory"
echo "demo: groups: $(id -G | wc -w), shown as 65534: $(id -G | tr ' ' '\n' | grep -cx 65534), new file group $(stat -c %g "$T/$M" 2>/dev/null || echo -) (primary $(id -g))"
if [ -n "$3" ]; then echo "demo: $3 resolves to $(command -v "$3" || echo nothing)"; fi`

func ephSteps(e *Env) []*Step {
	c := e.Cfg
	var steps []*Step
	if c.EphTree != "" {
		steps = append(steps, ephCurrentStep(e), ephGvxStep(e))
	}
	if c.DindImage != "" {
		steps = append(steps, ephStackStep(e))
	}
	return steps
}

// ephMarker is unique per user, host and run.
func ephMarker() string {
	hn, _ := os.Hostname()
	hn, _, _ = strings.Cut(hn, ".")
	return fmt.Sprintf("gvx-demo-%s-%s-%d", userName(), hn, os.Getpid())
}

// parseIDs reads the job's groups line.
func parseIDs(out string) ephIDs {
	var r ephIDs
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, "demo: groups: "); ok {
			_, err := fmt.Sscanf(rest, "%d, shown as 65534: %d, new file group %s (primary %d)", &r.groups, &r.nobody, &r.fileGid, &r.primary)
			r.ok = err == nil
		}
	}
	return r
}

// parseShim returns where the job found tool.
func parseShim(out, tool string) string {
	if tool == "" {
		return ""
	}
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, "demo: "+tool+" resolves to "); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// shimTool is the tool the shim check looks up, and the directory the shim
// is bound over: EPH_SHIM_TOOL, else the first executable in the first shim.
func shimTool(c *Config) (tool, dst string) {
	for _, sh := range c.EphShims {
		src, d, ok := strings.Cut(sh, ":")
		if !ok {
			continue
		}
		if c.EphShimTool != "" {
			if _, err := os.Stat(filepath.Join(src, c.EphShimTool)); err == nil {
				return c.EphShimTool, d
			}
			continue
		}
		ents, _ := os.ReadDir(src)
		for _, en := range ents {
			if fi, err := en.Info(); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
				return en.Name(), d
			}
		}
	}
	return "", ""
}

// idItems describes groups, file group and shims as result bullets.
func idItems(r ephRun, hostGroups int, tool, dst string) []string {
	var items []string
	if r.ids.ok {
		g := fmt.Sprintf("%d of your %d groups, with real ids", r.ids.groups, hostGroups)
		if r.ids.nobody > 0 {
			// Unmapped groups all become 65534, which id -G lists once.
			g = fmt.Sprintf("%d of your %d groups keep their ids; the other %d show as nobody (65534)", r.ids.groups-r.ids.nobody, hostGroups, hostGroups-(r.ids.groups-r.ids.nobody))
		}
		items = append(items, g)
		if r.ids.fileGid == strconv.Itoa(r.ids.primary) {
			items = append(items, "new files get your primary group ("+r.ids.fileGid+")")
		} else {
			items = append(items, fmt.Sprintf("new files get group %s (primary %d)", r.ids.fileGid, r.ids.primary))
		}
	}
	if tool != "" {
		switch {
		case r.shim == "" || r.shim == "nothing":
			items = append(items, "inside the sandbox, "+tool+" is not on PATH")
		case strings.HasPrefix(r.shim, strings.TrimSuffix(dst, "/")+"/"):
			items = append(items, "inside the sandbox, "+tool+" runs the shim: "+r.shim+" is the shim mounted over the host's "+dst)
		default:
			items = append(items, "inside the sandbox, "+tool+" runs the real host tool "+r.shim+" (no shim covers that directory), not the shim mounted over "+dst)
		}
	}
	return items
}

// parseEntries reads the count from the job's first line.
func parseEntries(out string) int {
	for _, l := range strings.Split(out, "\n") {
		if _, rest, ok := strings.Cut(l, " has "); ok && strings.HasPrefix(l, "demo: ") {
			n, _, _ := strings.Cut(rest, " ")
			if v, err := strconv.Atoi(n); err == nil {
				return v
			}
		}
	}
	return -1
}

// ephCheckHost reports whether the marker stayed out of the real project
// directory and the working directory file reached the host.
func ephCheckHost(emit Emit, tree, dir, marker string) (leaked, kept bool) {
	emit(KindSay, "")
	emit(KindSay, "From the host:")
	p := filepath.Join(tree, marker)
	emit(KindCmd, "$ ls "+shellQuote(p))
	if _, err := os.Lstat(p); err == nil {
		emit(KindOut, p)
		leaked = true
	} else {
		emit(KindOut, "ls: "+p+": No such file or directory")
	}
	f := filepath.Join(dir, marker+".txt")
	emit(KindCmd, "$ stat -c '%U:%G %n' "+shellQuote(f))
	if o := ownerOf(f); o != "" {
		emit(KindOut, o+" "+f)
		kept = true
	} else {
		emit(KindOut, "missing: "+f)
	}
	return leaked, kept
}

func ephCurrentStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "eph", Title: "Current approach: setuid bwrap launcher", Short: "Current launcher",
		What: "the sandbox the ephemeral testing project uses today: a setuid helper that starts bubblewrap with an empty in-memory " + c.EphTree + ", plus one read-only bind per storage area.\n\nThe job counts what it sees in the project directory, writes a marker there, and writes a file into the working directory. The marker must not reach the host; the working directory file must.\n\nThe launcher prepares its view of the host before every start, one bind per storage area, so this can take over a minute.",
		Run: func(ctx context.Context, emit Emit) Result {
			if c.EphLauncher == "" {
				return note("set EPH_LAUNCHER (and EPH_SETUP if it needs an environment) in site.env to compare with the current launcher.")
			}
			dir, err := e.Scratch()
			if err != nil {
				return note("%v", err)
			}
			marker := ephMarker()
			tool, dst := shimTool(c)
			if _, err := os.Lstat(filepath.Join(c.EphTree, marker)); err == nil {
				return note("%s already exists on the host; not running.", filepath.Join(c.EphTree, marker))
			}
			script := "cd " + shellQuote(dir) + "\n" + c.EphSetup + "\nexec " + c.EphLauncher + ` bash -c "$1" demo "$2" "$3" "$4"`
			for _, l := range strings.Split(strings.TrimSpace(c.EphSetup), "\n") {
				if strings.TrimSpace(l) != "" {
					emit(KindCmd, "$ "+strings.TrimSpace(l))
				}
			}
			emit(KindCmd, "$ "+c.EphLauncher+" bash -c '<job>' "+shellQuote(c.EphTree)+" "+marker+"   (job below; launcher output hidden)")
			for _, l := range strings.Split(ephInner, "\n") {
				emit(KindOut, "  "+l)
			}
			var out string
			var took time.Duration
			other := 0
			for try := 1; try <= 2; try++ {
				other = 0
				emit(KindStatus, fmt.Sprintf("starting the launcher (try %d of 2), this can take over a minute...", try))
				tryStart := time.Now()
				filter := func(k LineKind, t string) {
					if strings.HasPrefix(t, "demo: ") {
						emit(KindOut, t)
					} else {
						other++
						if other%200 == 0 {
							emit(KindStatus, fmt.Sprintf("launcher preparing (can take over a minute): %s, %d lines of its own output", fmtDur(time.Since(tryStart)), other))
						}
					}
				}
				out, err = e.Run(ctx, filter, false, "bash", "-c", script, "bash", ephInner, c.EphTree, marker, tool)
				took = time.Since(tryStart)
				if ctx.Err() != nil {
					return note("stopped.")
				}
				if err == nil && parseEntries(out) >= 0 {
					break
				}
				emit(KindSay, fmt.Sprintf("Try %d failed after %s: %s", try, fmtDur(took), lastLine(out)))
			}
			if err != nil || parseEntries(out) < 0 {
				return note("the current launcher did not run the job in two tries (see above).")
			}
			emit(KindSay, fmt.Sprintf("The launcher printed %d lines of its own, hidden here.", other))
			leaked, kept := ephCheckHost(emit, c.EphTree, dir, marker)
			n := parseEntries(out)
			run := ephRun{took: took, entries: n, ids: parseIDs(out), shim: parseShim(out, tool)}
			e.mu.Lock()
			e.ephCurrent = &run
			e.mu.Unlock()
			if leaked {
				return note("the marker reached the real %s.", c.EphTree)
			}
			items := []string{
				fmt.Sprintf("%s from start to finish", fmtDur(took)),
				fmt.Sprintf("the job saw %d entries in %s (an empty tmpfs plus what the launcher creates), and its marker was discarded", n, c.EphTree),
			}
			if kept {
				items = append(items, "the working directory file reached the host")
			}
			items = append(items, idItems(run, len(groups()), tool, dst)...)
			return ok("%s", bullets("Setuid helper, host view prepared before every start:", items))
		},
	}
}

// ephGvxArgs is the gvx command line for the same job.
func ephGvxArgs(e *Env, dir string) []string {
	c := e.Cfg
	a := []string{c.GVX, "run"}
	a = append(a, e.HostEnv()...)
	a = append(a, "--umask", "host",
		"--mount", "type=overlay,src="+c.EphTree+",dst="+c.EphTree+",driver=hostfs,symlinks=host,perms=host,scratch",
		"--mount", "type=bind,src="+dir+",dst="+dir+",perms=host,symlinks=host",
		"-w", dir)
	var first []string
	for _, s := range c.EphShims {
		if src, dst, ok := strings.Cut(s, ":"); ok {
			a = append(a, "--mount", "type=bind,src="+src+",dst="+dst+",readonly,perms=host,symlinks=host")
			first = append(first, dst)
		}
	}
	// Put the shim directories first on PATH, so a real copy of a tool
	// earlier on the host PATH cannot win over its shim.
	a = shimsFirst(a, first)
	for _, kv := range c.EphEnv {
		a = append(a, "-e", kv)
	}
	return a
}

func ephGvxStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "eph", Title: "The same job in gvx", Short: "Same job in gvx",
		What: "the same job in gvx, with no setuid helper and nothing prepared ahead of time.\n\n" + c.EphTree + " is a copy-on-write overlay of the real directory: the job sees the real files, and anything it writes is thrown away at exit. Everything else is the host, read only, through your own groups, with autofs mounting storage on first use. Only the working directory is writable on the host.\n\nThe job also reports your groups, the group its new file got, and which copy of a shimmed tool it finds on PATH. Here the shim directories come first on PATH, so the shim wins over a real copy elsewhere on PATH; the current launcher could do the same.\n\nCompare the start time and what the job saw in the project directory with the current launcher.",
		Run: func(ctx context.Context, emit Emit) Result {
			if !under(c.EphTree, c.MountRoots) {
				return note("EPH_TREE %s is not under MOUNT_ROOTS, so gvx would not see the host around it.", c.EphTree)
			}
			dir, err := e.Scratch()
			if err != nil {
				return note("%v", err)
			}
			marker := ephMarker() + "-gvx"
			tool, dst := shimTool(c)
			if _, err := os.Lstat(filepath.Join(c.EphTree, marker)); err == nil {
				return note("%s already exists on the host; not running.", filepath.Join(c.EphTree, marker))
			}
			args := append(ephGvxArgs(e, dir), c.Image, "sh", "-c", ephInner, "sh", c.EphTree, marker, tool)
			show := append(append([]string{}, args[:len(args)-5]...), "sh", "-c", "<job>", c.EphTree, marker, tool)
			emit(KindCmd, displayCommand(e.withCache(show), c.EvalDir)+"   (the same job)")
			s := time.Now()
			out, err := e.Run(ctx, emit, false, args...)
			took := time.Since(s)
			for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.HasPrefix(l, "demo: ") {
					emit(KindOut, l)
				}
			}
			if ctx.Err() != nil {
				return note("stopped.")
			}
			n := parseEntries(out)
			if err != nil || n < 0 {
				emit(KindOut, lastLine(out))
				return note("the gvx run failed (see above).")
			}
			leaked, kept := ephCheckHost(emit, c.EphTree, dir, marker)
			if leaked {
				return note("the marker reached the real %s.", c.EphTree)
			}
			items := []string{
				fmt.Sprintf("%s from start to finish", fmtDur(took)),
				fmt.Sprintf("the job saw the real %s (%d entries) and its marker was discarded", c.EphTree, n),
			}
			if kept {
				items = append(items, "the working directory file reached the host, owned by you")
			}
			run := ephRun{took: took, entries: n, ids: parseIDs(out), shim: parseShim(out, tool)}
			items = append(items, idItems(run, len(groups()), tool, dst)...)
			e.mu.Lock()
			cur := e.ephCurrent
			e.mu.Unlock()
			if cur != nil {
				cmp := fmt.Sprintf("current launcher: %s, and %d entries in an empty project directory", fmtDur(cur.took), cur.entries)
				if cur.ids.ok && run.ids.ok && cur.ids.nobody != run.ids.nobody {
					cmp += fmt.Sprintf("; %d of your groups lost their ids there, none here", len(groups())-(cur.ids.groups-cur.ids.nobody))
				}
				items = append(items, cmp)
			} else {
				items = append(items, "run the current launcher demo first for a side by side")
			}
			return ok("%s", bullets("No setuid helper, nothing prepared ahead of time:", items))
		},
	}
}

// shimsFirst rewrites the -e PATH=... argument so dirs come first.
func shimsFirst(args, dirs []string) []string {
	if len(dirs) == 0 {
		return args
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], "PATH=") {
			args[i+1] = "PATH=" + strings.Join(dirs, ":") + ":" + strings.TrimPrefix(args[i+1], "PATH=")
			return args
		}
	}
	return append(args, "-e", "PATH="+strings.Join(dirs, ":")+":/usr/local/bin:/usr/bin:/bin")
}

// composeFile is a two-service stack: a web server with a healthcheck and a
// client that waits for it to be healthy and reaches it by service name.
func composeFile(image string) string {
	return `services:
  web:
    image: ` + image + `
    command: ["sh", "-c", "mkdir -p /www && echo hello-from-web >/www/index.html && exec httpd -f -p 8080 -h /www"]
    ports: ["0:8080"]
    healthcheck:
      test: ["CMD", "wget", "-q", "-O-", "http://127.0.0.1:8080/"]
      interval: 1s
      retries: 30
  client:
    image: ` + image + `
    depends_on:
      web: {condition: service_healthy}
    command: ["sh", "-c", "wget -q -O- http://web:8080/ && echo client-reached-web-by-name; exec sleep 3600"]
`
}

// stackScript runs inside the dind sandbox: dockerd, compose up, then it
// reports the port and waits for the host to say stop.
const stackScript = `export DOCKER_HOST=unix:///var/run/docker.sock
echo "demo: sandbox up, starting dockerd"
(dockerd-entrypoint.sh dockerd $MIRROR >/work/dockerd.log 2>&1 &)
i=0; until docker info >/dev/null 2>&1; do i=$((i+1)); if [ $i -gt 240 ]; then echo "demo: dockerd did not start in 2 minutes"; exit 1; fi; sleep 0.5; done
echo "demo: dockerd ready, running compose up"
cd /work || exit 1
docker compose -p gvxdemo up -d --wait 2>&1 | sed 's/^/compose: /'
docker compose -p gvxdemo port web 8080 >/work/port.tmp && mv /work/port.tmp /work/port
i=0; until docker compose -p gvxdemo logs --no-log-prefix client 2>/dev/null | grep -q client-reached; do i=$((i+1)); [ $i -gt 40 ] && break; sleep 0.25; done
docker compose -p gvxdemo logs --no-log-prefix client 2>&1 | head -3 | sed 's/^/demo: client: /'
until [ -e /work/stop ]; do sleep 0.3; done
docker compose -p gvxdemo down -t 1 >/dev/null 2>&1
echo "demo: stack down"`

func ephStackStep(e *Env) *Step {
	c := e.Cfg
	return &Step{
		Group: "eph", Title: "Its service stack, with no Docker on the host", Short: "Service stack, no Docker",
		What: "the tests also need a stack of services started with docker compose. Here a real dockerd, the docker CLI and compose run inside one gvx sandbox, so the host needs no Docker install and no daemon.\n\nThe stack is small: a web server with a healthcheck, and a client that waits for it to be healthy and reaches it by service name. The compose file is unchanged from what Docker would run. The port compose picks is published on the host's 127.0.0.1, and the host fetches the page. Then a second sandbox, set up like the test job, fetches it through host.docker.internal, the way tests reach their services.\n\nThe Docker data lives in a disk image in the demo's scratch directory and image layers in the demo cache, never in your home directory. Each run starts with empty Docker data, so it includes the image pulls. The first run also fills the gvx image cache with the dind image, which can take minutes.",
		Run: func(ctx context.Context, emit Emit) Result {
			dir, err := e.Scratch()
			if err != nil {
				return note("%v", err)
			}
			work := filepath.Join(dir, "stack")
			if err := os.MkdirAll(work, 0o755); err != nil {
				return note("%v", err)
			}
			if err := os.WriteFile(filepath.Join(work, "compose.yml"), []byte(composeFile(c.WebImage)), 0o644); err != nil {
				return note("%v", err)
			}
			emit(KindSay, "compose.yml:")
			for _, l := range strings.Split(strings.TrimRight(composeFile(c.WebImage), "\n"), "\n") {
				emit(KindOut, "  "+l)
			}
			mirror := ""
			if c.DindMirror != "" {
				mirror = "--registry-mirror=" + c.DindMirror
			}
			args := []string{c.GVX, "run", "--auto-publish",
				"-v", work + ":/work",
				"--mount", "type=volume,src=" + filepath.Join(dir, "docker.ext4") + ",dst=/var/lib/docker",
				"-e", "MIRROR=" + mirror,
				c.DindImage, "sh", "-c", stackScript}
			show := append(append([]string{}, args[:len(args)-1]...), "<start dockerd, compose up, wait>")
			emit(KindSay, "")
			start := time.Now()
			// A ticker keeps the elapsed time visible: rungvx prints nothing
			// while it pulls, and dockerd and compose can be quiet for a while.
			var smu sync.Mutex
			stage := "pulling the dind image into the gvx cache"
			setStage := func(s string) { smu.Lock(); stage = s; smu.Unlock() }
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			go func() {
				for range tick.C {
					if ctx.Err() != nil {
						return
					}
					smu.Lock()
					s := stage
					smu.Unlock()
					emit(KindStatus, fmt.Sprintf("%s: %s", s, fmtDur(time.Since(start))))
				}
			}()
			pull := []string{c.GVX, "pull", c.DindImage}
			emit(KindCmd, displayCommand(e.withCache(pull), c.EvalDir))
			if out, err := e.Run(ctx, emit, false, pull...); err != nil {
				if ctx.Err() != nil {
					return note("stopped.")
				}
				emit(KindOut, lastLine(out))
				return note("rungvx could not pull %s.", c.DindImage)
			}
			emit(KindOut, fmt.Sprintf("pulled in %s", fmtDur(time.Since(start))))
			setStage("starting the sandbox")
			emit(KindCmd, displayCommand(e.withCache(show), c.EvalDir)+"   (in the background)")
			done := make(chan error, 1)
			go func() {
				_, err := e.Run(ctx, func(k LineKind, t string) {
					switch {
					case strings.HasPrefix(t, "demo: "):
						emit(KindOut, t)
						switch {
						case strings.Contains(t, "starting dockerd"):
							setStage("starting dockerd")
						case strings.Contains(t, "compose up"):
							setStage("compose up (pulls the service images)")
						}
					case strings.HasPrefix(t, "compose: "),
						strings.Contains(t, "auto-published"), strings.Contains(t, "unpublished"):
						emit(KindOut, t)
					default:
						setStage(t)
					}
				}, false, args...)
				done <- err
			}()
			stopStack := func() {
				_ = os.WriteFile(filepath.Join(work, "stop"), nil, 0o644)
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					e.Cancel()
					<-done
				}
			}
			var port string
			for port == "" {
				select {
				case err := <-done:
					dockerdTail(emit, work)
					return note("the sandbox exited before the stack was up: %v.", err)
				case <-ctx.Done():
					<-done
					return note("stopped.")
				case <-time.After(500 * time.Millisecond):
				}
				if b, err := os.ReadFile(filepath.Join(work, "port")); err == nil {
					s := strings.TrimSpace(string(b))
					port = s[strings.LastIndexByte(s, ':')+1:]
				}
				if time.Since(start) > 5*time.Minute {
					stopStack()
					dockerdTail(emit, work)
					return note("the stack was not up within 5 minutes (dockerd log above).")
				}
			}
			defer stopStack()
			url := "http://127.0.0.1:" + port + "/"
			emit(KindCmd, "$ curl "+url)
			cl := &http.Client{Timeout: 2 * time.Second}
			for i := 0; i < 20; i++ {
				resp, err := cl.Get(url)
				if err == nil {
					body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
					resp.Body.Close()
					emit(KindOut, strings.TrimSpace(string(body)))
					up := time.Since(start)
					if strings.Contains(string(body), "hello-from-web") {
						items := []string{
							fmt.Sprintf("%s from a cold start to the page on the host, image pulls included", fmtDur(up)),
							"the healthcheck gated the client, which reached the web server by service name",
							"the port compose picked was published on 127.0.0.1:" + port,
						}
						j, joined := ephJoin(ctx, e, emit, dir, port)
						items = append(items, j)
						if !joined {
							return note("%s", bullets("The stack ran inside gvx, but a test sandbox could not reach it:", items))
						}
						return ok("%s", bullets("The stack ran inside gvx with no Docker on the host:", items))
					}
					return note("127.0.0.1:%s answered, but not with the expected page.", port)
				}
				if !sleepCtx(ctx, 500*time.Millisecond) {
					return note("stopped.")
				}
			}
			return note("nothing answered on 127.0.0.1:%s.", port)
		},
	}
}

// joinScript fetches a URL with whatever the image has.
const joinScript = `u=$1
{ wget -q -O- "$u" 2>/dev/null || curl -fsS "$u" 2>/dev/null || python3 -c 'import sys,urllib.request; print(urllib.request.urlopen(sys.argv[1]).read().decode())' "$u" 2>&1; } | head -3`

// ephJoin runs a second sandbox, set up like the test job's (when EPH_TREE
// is set), that reaches the stack through host.docker.internal, the way the
// tests would reach their services. It returns one result bullet.
func ephJoin(ctx context.Context, e *Env, emit Emit, dir, port string) (string, bool) {
	c := e.Cfg
	emit(KindSay, "")
	emit(KindSay, "From a second sandbox, as the tests would reach their services:")
	a := []string{c.GVX, "run"}
	if c.EphTree != "" {
		a = ephGvxArgs(e, dir)
	}
	url := "http://host.docker.internal:" + port + "/"
	args := append(a, c.Image, "sh", "-c", joinScript, "sh", url)
	show := append(append([]string{}, args[:len(args)-4]...), "sh", "-c", "<fetch "+url+">")
	emit(KindCmd, displayCommand(e.withCache(show), c.EvalDir))
	s := time.Now()
	out, _ := e.Run(ctx, emit, false, args...)
	took := time.Since(s)
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		emit(KindOut, l)
	}
	if strings.Contains(out, "hello-from-web") {
		return fmt.Sprintf("a test sandbox reached the stack at host.docker.internal:%s in %s", port, fmtDur(took)), true
	}
	return "a test sandbox could not reach the stack at host.docker.internal:" + port + " (see above)", false
}

// dockerdTail shows the end of the dockerd log the sandbox left in work.
func dockerdTail(emit Emit, work string) {
	b, err := os.ReadFile(filepath.Join(work, "dockerd.log"))
	if err != nil {
		emit(KindSay, "No dockerd log: dockerd never started (the sandbox may still have been pulling its image).")
		return
	}
	l := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(l) > 8 {
		l = l[len(l)-8:]
	}
	emit(KindSay, "Last lines of the dockerd log:")
	for _, x := range l {
		emit(KindOut, "  "+x)
	}
}
