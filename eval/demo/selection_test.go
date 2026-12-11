package main

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func selModel(t *testing.T) (*model, *[]string) {
	var copied []string
	old := clipboard
	clipboard = func(s string) []string { copied = append(copied, s); return []string{"test"} }
	t.Cleanup(func() { clipboard = old })
	st := &Step{Group: "gpu", Title: "GPU rounds", What: "w", Run: func(ctx context.Context, emit Emit) Result {
		emit(KindOut, "  round 1: host 77.6, gvx 81.7 TFLOPS")
		emit(KindOut, "  round 2: host 82.5, gvx 77.4 TFLOPS")
		emit(KindOut, "  round 3: host 84.9, gvx 83.9 TFLOPS")
		return Result{OK: true, Text: "same speed"}
	}}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), []*Step{st})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	press(m, "enter")
	drain(t, m)
	return m, &copied
}

func click(m *model, a tea.MouseAction, x, y int) tea.Cmd {
	_, cmd := m.Update(tea.MouseMsg{X: x, Y: y, Action: a, Button: tea.MouseButtonLeft})
	return cmd
}

// lineAt finds the screen row of the content line holding s.
func lineAt(t *testing.T, m *model, s string) int {
	_, oy := m.outputOrigin()
	for i, l := range m.plain {
		if strings.Contains(l, s) {
			return oy + i - m.vp.YOffset
		}
	}
	t.Fatalf("no line with %q in %q", s, m.plain)
	return 0
}

func TestDragSelectsOnlyThePanel(t *testing.T) {
	m, copied := selModel(t)
	ox, _ := m.outputOrigin()
	y1, y3 := lineAt(t, m, "round 1"), lineAt(t, m, "round 3")
	click(m, tea.MouseActionPress, ox, y1)
	click(m, tea.MouseActionMotion, ox+60, y3)
	click(m, tea.MouseActionRelease, ox+60, y3)
	want := "  round 1: host 77.6, gvx 81.7 TFLOPS\n  round 2: host 82.5, gvx 77.4 TFLOPS\n  round 3: host 84.9, gvx 83.9 TFLOPS"
	if len(*copied) != 1 || (*copied)[0] != want {
		t.Fatalf("copied %q, want %q", *copied, want)
	}
	if !strings.Contains(m.View(), "copied 3 lines") {
		t.Error("no flash after copying")
	}
	if strings.Contains((*copied)[0], "gvx demos") || strings.Contains((*copied)[0], "│") {
		t.Error("selection picked up the sidebar or borders")
	}
}

func TestDoubleClickWordAndEscClears(t *testing.T) {
	m, copied := selModel(t)
	ox, _ := m.outputOrigin()
	y := lineAt(t, m, "round 2")
	x := ox + strings.Index(m.plain[y-m.vp.YOffset-func() int { _, oy := m.outputOrigin(); return oy }()], "82.5")
	click(m, tea.MouseActionPress, x, y)
	click(m, tea.MouseActionRelease, x, y)
	click(m, tea.MouseActionPress, x, y)
	if len(*copied) != 1 || (*copied)[0] != "82.5," {
		t.Fatalf("double click copied %q", *copied)
	}
	press(m, "esc")
	if m.sel2.active {
		t.Error("esc did not clear the selection")
	}
}

func TestClickOutsideIsIgnored(t *testing.T) {
	m, copied := selModel(t)
	click(m, tea.MouseActionPress, 3, 5)
	click(m, tea.MouseActionMotion, 10, 8)
	click(m, tea.MouseActionRelease, 10, 8)
	if len(*copied) != 0 {
		t.Errorf("a drag in the sidebar copied %q", *copied)
	}
}

func TestOSC52(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TERM", "xterm-256color")
	if got := osc52("hi"); got != "\x1b]52;c;aGk=\x07" {
		t.Errorf("got %q", got)
	}
	t.Setenv("TMUX", "/tmp/x")
	if got := osc52("hi"); !strings.HasPrefix(got, "\x1bPtmux;\x1b\x1b]52") {
		t.Errorf("tmux: %q", got)
	}
}

// The origin must match where View really draws the output panel.
func TestOutputOriginMatchesView(t *testing.T) {
	m, _ := selModel(t)
	ox, _ := m.outputOrigin()
	rows := strings.Split(ansi.Strip(m.View()), "\n")
	y := lineAt(t, m, "round 2")
	got := ansi.Cut(rows[y], ox, ox+40)
	if !strings.HasPrefix(got, "  round 2: host 82.5") {
		t.Fatalf("row %d at column %d is %q", y, ox, got)
	}
}
