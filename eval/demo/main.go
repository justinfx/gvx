// Command gvx-demo walks colleagues through short demos of rungvx: startup,
// limits, running as the host user on project trees, and GPUs.
//
// It reads site settings from eval/site.env (git-ignored) next to its own
// bin directory, or from the environment. In a terminal it is a full-screen
// TUI; with --plain or without a terminal it prints the same text.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/term"
)

// Config holds the site settings and binaries.
type Config struct {
	EvalDir       string
	GVX           string
	GVXGPU        string
	Image         string
	MountRoots    []string
	LinkfarmDir   string
	GroupDir      string
	SafeTmp       string
	NoWritePrefix string
	ABIVersion    string
	CompareDocker bool
	TreeName      string // what users call the project tree, as a noun phrase (site.env PROJECT_TREE_NAME)

	CacheDir string // rungvx layer cache (site.env GVX_CACHE_DIR); see Env.CacheDir

	// Ephemeral testing demos (eph.go). EphTree empty hides them.
	EphTree     string   // project directory tests get a disposable copy of
	EphSetup    string   // shell lines that put the current launcher on PATH
	EphLauncher string   // the current sandbox launcher, as a command prefix
	EphEnv      []string // KEY=VALUE pairs set inside both sandboxes
	EphShims    []string // SRC:DST read-only binds of a host dir over another path
	EphShimTool string   // a tool the shims replace; default: first executable in the first shim
	DindImage   string   // image with dockerd, the docker CLI and compose
	DindMirror  string   // registry mirror for dockerd inside the sandbox
	WebImage    string   // small image with sh, httpd and wget for the stack demo

	dockerOnce sync.Once
	docker     bool
}

func main() {
	plain := flag.Bool("plain", false, "print the demos as text instead of the full-screen view")
	only := flag.String("only", "", "run one group: run, limits, isolation, docker, project, perf, gpu or eph")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: gvx-demo [--plain] [--only run|limits|isolation|docker|project|perf|gpu|eph]\n\n")
		fmt.Fprintf(os.Stderr, "Settings come from eval/site.env or the environment: IMAGE, MOUNT_ROOTS,\n")
		fmt.Fprintf(os.Stderr, "LINKFARM_DIR, GROUP_DIR, SAFE_TMP, NO_WRITE_PREFIX, ABI_VERSION, COMPARE_DOCKER, GVX_CACHE_DIR,\n")
		fmt.Fprintf(os.Stderr, "EPH_TREE, EPH_SETUP, EPH_LAUNCHER, EPH_ENV, EPH_SHIMS, EPH_SHIM_TOOL, DIND_IMAGE, DIND_MIRROR, WEB_IMAGE.\n")
	}
	flag.Parse()

	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gvx-demo:", err)
		os.Exit(1)
	}
	env := newEnv(cfg)
	defer env.Cleanup()

	steps := allSteps(env)
	if *only != "" {
		var f []*Step
		for _, s := range steps {
			if s.Group == *only {
				f = append(f, s)
			}
		}
		if len(f) == 0 {
			fmt.Fprintf(os.Stderr, "gvx-demo: no group %q\n", *only)
			os.Exit(2)
		}
		steps = f
	}

	if *plain || !term.IsTerminal(int(os.Stdout.Fd())) {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sig
			env.Cancel()
			env.Cleanup()
			os.Exit(130)
		}()
		runPlain(env, steps)
		return
	}
	// The TUI handles the mouse: a drag in the output panel selects and copies
	// only that panel. Shift+drag still gives the terminal's own selection.
	m := newModel(env, steps)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	// Closing the terminal sends SIGHUP; quit normally so the scratch files
	// are removed. (Bubble Tea already handles SIGINT and SIGTERM.)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() { <-hup; p.Quit() }()
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "gvx-demo:", err)
	}
	env.Cancel()
	fmt.Print(m.report())
}

// loadConfig finds the eval directory and reads site.env through bash, so the
// file keeps its shell syntax ($EVAL_DIR, $SAFE_TMP in values).
func loadConfig() (*Config, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	evalDir := os.Getenv("EVAL_DIR")
	if evalDir == "" {
		evalDir = filepath.Dir(filepath.Dir(exe))
	}
	vars := map[string]string{}
	site := filepath.Join(evalDir, "site.env")
	if _, err := os.Stat(site); err == nil {
		cmd := exec.Command("bash", "-c", `set -a; EVAL_DIR="$1"; . "$2" >/dev/null; env -0`, "bash", evalDir, site)
		cmd.Stdin = nil
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", site, err)
		}
		for _, kv := range bytes.Split(out, []byte{0}) {
			if k, v, ok := strings.Cut(string(kv), "="); ok {
				vars[k] = v
			}
		}
	}
	get := func(k, def string) string {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			return v
		}
		if v := vars[k]; v != "" {
			return v
		}
		return def
	}
	c := &Config{
		EvalDir:       evalDir,
		GVX:           get("GVX", filepath.Join(evalDir, "bin", "rungvx")),
		GVXGPU:        get("GVX_GPU", filepath.Join(evalDir, "bin", "rungvx-ext")),
		Image:         get("IMAGE", ""),
		MountRoots:    strings.Fields(get("MOUNT_ROOTS", "")),
		LinkfarmDir:   get("LINKFARM_DIR", ""),
		GroupDir:      get("GROUP_DIR", ""),
		SafeTmp:       get("SAFE_TMP", ""),
		NoWritePrefix: get("NO_WRITE_PREFIX", ""),
		ABIVersion:    get("ABI_VERSION", ""),
		CompareDocker: get("COMPARE_DOCKER", "1") == "1",
		TreeName:      get("PROJECT_TREE_NAME", "the project tree"),
		CacheDir:      get("GVX_CACHE_DIR", ""),
		EphTree:       get("EPH_TREE", ""),
		EphSetup:      get("EPH_SETUP", ""),
		EphLauncher:   get("EPH_LAUNCHER", ""),
		EphEnv:        strings.Fields(get("EPH_ENV", "")),
		EphShims:      strings.Fields(get("EPH_SHIMS", "")),
		EphShimTool:   get("EPH_SHIM_TOOL", ""),
		DindImage:     get("DIND_IMAGE", ""),
		DindMirror:    get("DIND_MIRROR", ""),
		WebImage:      get("WEB_IMAGE", "busybox:1.36"),
	}
	if c.Image == "" {
		return nil, errors.New("set IMAGE in " + site + " or the environment")
	}
	if _, err := os.Stat(c.GVX); err != nil {
		return nil, fmt.Errorf("%s missing (eval/build.sh builds it)", c.GVX)
	}
	return c, nil
}

// firstLine returns the first line of s.
func firstLine(s string) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	if sc.Scan() {
		return sc.Text()
	}
	return ""
}
