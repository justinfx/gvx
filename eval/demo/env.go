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

// noise lists output lines that only distract in a demo.
var noise = []string{"rungvx: platform=", "gvx: warning: extension host devices"}

// Run shows args as a command line (when show is set), runs it with stdin
// from /dev/null in its own process group, streams its output lines, and
// returns them. Cancelling ctx kills the whole group.
func (e *Env) Run(ctx context.Context, emit Emit, show bool, args ...string) (string, error) {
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
			src := strings.TrimPrefix(args[i], "type=bind,src=")
			src, _, _ = strings.Cut(src, ",")
			out = append(out, "--mount", src)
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
