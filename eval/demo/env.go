package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// LineKind tells the views how to style one line of a step's output.
type LineKind int

const (
	KindSay LineKind = iota // explanation printed by the demo
	KindCmd                 // a command, as typed
	KindOut                 // output of a command
	// KindStatus is a progress line: it replaces the status line before it,
	// and the next line of any other kind replaces it.
	KindStatus
)

// Emit receives the lines of one running step.
type Emit func(kind LineKind, text string)

// Env is the shared state of a demo session: settings, scratch space, the
// running step's cancel function, and values one step hands to a later one.
type Env struct {
	backendOnce sync.Once
	backendList []string
	Cfg         *Config

	mu       sync.Mutex
	cancel   context.CancelFunc
	scratch  string
	cleanups []string

	// Set by the project steps for the Docker comparison.
	GroupDirReal string
	cacheOnce    sync.Once
	cacheDir     string
	cacheErr     error

	// Set by the ephemeral testing steps for the side by side result.
	ephCurrent *ephRun
}

func newEnv(cfg *Config) *Env { return &Env{Cfg: cfg} }

// Begin returns a context for one step run and cancels any earlier one.
func (e *Env) Begin() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		e.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	return ctx
}

// Cancel stops the running step and its sandboxes.
func (e *Env) Cancel() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
}

// Scratch returns a fresh directory below the realpath of SAFE_TMP, created on
// first use and removed by Cleanup.
func (e *Env) Scratch() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.scratch != "" {
		return e.scratch, nil
	}
	if e.Cfg.SafeTmp == "" || e.Cfg.NoWritePrefix == "" {
		return "", errors.New("set SAFE_TMP and NO_WRITE_PREFIX in site.env")
	}
	real, err := filepath.EvalSymlinks(e.Cfg.SafeTmp)
	if err != nil {
		return "", fmt.Errorf("SAFE_TMP: %w", err)
	}
	if err := checkWritable(real, e.Cfg.NoWritePrefix); err != nil {
		return "", err
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	// A fresh directory per run, so runs by different people, or on
	// different hosts sharing SAFE_TMP, never touch each other's files.
	dir, err := os.MkdirTemp(real, fmt.Sprintf("gvx-demo-%s-%s-", userName(), host))
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", err
	}
	e.scratch = dir
	return dir, nil
}

// checkWritable refuses a path inside the no-write prefix.
func checkWritable(real, noWrite string) error {
	p := filepath.Clean(noWrite)
	if real == p || strings.HasPrefix(real, p+"/") {
		return fmt.Errorf("%s resolves inside NO_WRITE_PREFIX %s", real, p)
	}
	return nil
}

// RemoveLater registers a file for Cleanup.
func (e *Env) RemoveLater(path string) {
	e.mu.Lock()
	e.cleanups = append(e.cleanups, path)
	e.mu.Unlock()
}

// Cleanup removes the scratch directory and registered files.
func (e *Env) Cleanup() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.cleanups {
		_ = os.Remove(f)
	}
	e.cleanups = nil
	if e.scratch != "" {
		_ = os.RemoveAll(e.scratch)
		e.scratch = ""
	}
}

// CacheDir is where rungvx keeps image layers and named volumes for the
// demo. Without a setting, rungvx would use ~/.cache/gvx, which is a network
// home with a quota on many workstations. Order: GVX_CACHE_DIR from site.env;
// gvx's default when the user set XDG_CACHE_HOME outside their home (no flag); else a
// per-user directory under the realpath of SAFE_TMP. It is kept between runs
// so later runs start warm.
func (e *Env) CacheDir() (string, error) {
	e.cacheOnce.Do(func() {
		e.cacheDir, e.cacheErr = pickCacheDir(e.Cfg.CacheDir, os.Getenv("XDG_CACHE_HOME"), os.Getenv("HOME"), e.Cfg.SafeTmp, e.Cfg.NoWritePrefix)
		if e.cacheErr == nil && e.cacheDir != "" {
			e.cacheErr = os.MkdirAll(e.cacheDir, 0o700)
		}
	})
	return e.cacheDir, e.cacheErr
}

func pickCacheDir(set, xdg, home, safeTmp, noWrite string) (string, error) {
	if set != "" {
		return set, nil
	}
	if xdg != "" && filepath.IsAbs(xdg) && (home == "" || !under(xdg, []string{home})) {
		// gvx's own default ($XDG_CACHE_HOME/gvx/layers) is already safe:
		// pass nothing, so the demo shares the cache the user already has.
		return "", nil
	}
	if safeTmp == "" || noWrite == "" {
		return "", errors.New("set GVX_CACHE_DIR, or SAFE_TMP and NO_WRITE_PREFIX, in site.env: image layers must not go to the network home")
	}
	real, err := filepath.EvalSymlinks(safeTmp)
	if err != nil {
		return "", fmt.Errorf("SAFE_TMP: %w", err)
	}
	if err := checkWritable(real, noWrite); err != nil {
		return "", err
	}
	return filepath.Join(real, "gvx-demo-cache-"+userName()), nil
}

// withCache adds -cache-dir to a rungvx run command line. If no safe cache
// directory can be found it leaves args alone and the run fails visibly
// with the reason instead of filling the home directory.
func (e *Env) withCache(args []string) []string {
	if len(args) < 2 || (args[1] != "run" && args[1] != "pull") || (args[0] != e.Cfg.GVX && args[0] != e.Cfg.GVXGPU) {
		return args
	}
	dir, err := e.CacheDir()
	if err != nil {
		// Refuse rather than fall back to ~/.cache.
		return []string{"sh", "-c", "echo \"gvx-demo: $1\" >&2; exit 1", "sh", err.Error()}
	}
	if dir == "" {
		return args
	}
	out := append([]string{args[0], args[1], "-cache-dir", dir}, args[2:]...)
	return out
}

// noise lists output lines that only distract in a demo.
var noise = []string{"rungvx: platform=", "gvx: warning: extension host devices"}

// Run shows args as a command line (when show is set), runs it with stdin
// from /dev/null in its own process group, streams its output lines, and
// returns them. Cancelling ctx kills the whole group.
func (e *Env) Run(ctx context.Context, emit Emit, show bool, args ...string) (string, error) {
	args = e.withCache(args)
	if show {
		emit(KindCmd, displayCommand(args, e.Cfg.EvalDir))
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		emit(KindOut, err.Error())
		return "", err
	}
	var b strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			l := sc.Text()
			if isNoise(l) {
				continue
			}
			b.WriteString(l)
			b.WriteByte('\n')
			if show {
				emit(KindOut, l)
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	return b.String(), err
}

// Time runs args quietly and returns how long the whole run took.
func (e *Env) Time(ctx context.Context, args ...string) (time.Duration, error) {
	s := time.Now()
	_, err := e.Run(ctx, func(LineKind, string) {}, false, args...)
	return time.Since(s), err
}

func isNoise(l string) bool {
	for _, n := range noise {
		if strings.HasPrefix(l, n) {
			return true
		}
	}
	return false
}

// HostEnv returns the rungvx arguments that run the sandbox as the host user,
// with MOUNT_ROOTS (and any extra directory outside them) bound read only
// with host permissions and links, and the caller's environment.
func (e *Env) HostEnv(extra ...string) []string {
	roots := append([]string(nil), e.Cfg.MountRoots...)
	for _, d := range extra {
		if !under(d, roots) {
			roots = append(roots, d)
		}
	}
	a := []string{"--user=host"}
	for _, r := range roots {
		a = append(a, "--mount", "type=bind,src="+r+",dst="+r+",readonly,perms=host,symlinks=host")
	}
	for _, v := range []string{"PATH", "LD_LIBRARY_PATH", "PYTHONPATH", "PYTHONHOME", "VIRTUAL_ENV", "CONDA_PREFIX"} {
		if s := os.Getenv(v); s != "" {
			a = append(a, "-e", v+"="+s)
		}
	}
	return append(a, "-e", "HOME=/tmp", "-e", "USER="+userName())
}

func under(d string, roots []string) bool {
	for _, r := range roots {
		if d == r || strings.HasPrefix(d+"/", strings.TrimSuffix(r, "/")+"/") {
			return true
		}
	}
	return false
}

func userName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

// displayCommand renders args the way a person would type them, shortened:
// environment values are elided, mounts show their source, host driver
// files are counted, and the eval bin directory is dropped.
func displayCommand(args []string, evalDir string) string {
	var out []string
	libs := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-e" && i+1 < len(args):
			i++
			k, _, _ := strings.Cut(args[i], "=")
			out = append(out, "-e", k+"=...")
			continue
		case a == "--mount" && i+1 < len(args):
			i++
			if src, ok := strings.CutPrefix(args[i], "type=bind,src="); ok {
				src, _, _ = strings.Cut(src, ",")
				out = append(out, "--mount", src)
			} else {
				out = append(out, "--mount", shellQuote(args[i]))
			}
			continue
		case a == "-v" && i+1 < len(args):
			i++
			if strings.HasPrefix(args[i], "/usr/") {
				libs++
				continue
			}
			out = append(out, "-v", shellQuote(args[i]))
			continue
		}
		out = append(out, shellQuote(a))
	}
	s := "$ " + strings.Join(out, " ")
	if libs > 0 {
		s += fmt.Sprintf(" (+ %d host driver files)", libs)
	}
	return s
}

// shellQuote quotes s for a POSIX shell when it needs quoting.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n'\"$;|&<>()*?`\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
