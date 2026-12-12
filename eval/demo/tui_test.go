package main

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// drain feeds messages from running steps back into the model until nothing
// runs and nothing is queued.
func drain(t *testing.T, m *model) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for m.cur >= 0 || len(m.queue) > 0 {
		select {
		case msg := <-m.ch:
			m.Update(msg)
		case <-deadline:
			t.Fatal("steps did not finish")
		}
	}
}

func press(m *model, k string) {
	switch k {
	case "enter":
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	case "down":
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
	case "esc":
		m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	default:
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	}
}

func fakeStep(group, title string, okv bool) *Step {
	return &Step{Group: group, Title: title, What: "shows " + title, Run: func(ctx context.Context, emit Emit) Result {
		emit(KindCmd, "$ echo "+title)
		emit(KindOut, "out of "+title)
		return Result{OK: okv, Text: title + " done"}
	}}
}

func TestModelLayoutAndNavigation(t *testing.T) {
	steps := []*Step{fakeStep("run", "one", true), fakeStep("run", "two", false), fakeStep("gpu", "three", true)}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), steps)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})

	v := m.View()
	for _, want := range []string{"START AND STARTUP", "GPU", "one", "three", "· 3 to run", "1/3", "What this shows:", "Not run yet"} {
		if !strings.Contains(v, want) {
			t.Errorf("first view lacks %q:\n%s", want, v)
		}
	}

	// Moving the selection does not run anything.
	press(m, "down")
	if m.cur >= 0 || m.state[1].result != nil {
		t.Fatal("selection started a run")
	}
	if !strings.Contains(m.View(), "2/3") {
		t.Error("detail panel did not follow the selection")
	}

	press(m, "enter")
	drain(t, m)
	v = m.View()
	for _, want := range []string{"❯ echo two", "out of two", "Note: two done", "! 1"} {
		if !strings.Contains(v, want) {
			t.Errorf("after running two, view lacks %q:\n%s", want, v)
		}
	}

	// "a" runs what is left, in order, and the selection follows.
	press(m, "a")
	drain(t, m)
	if m.state[0].result == nil || m.state[2].result == nil {
		t.Fatal("run all left steps unrun")
	}
	if m.sel != 2 {
		t.Errorf("selection at %d after run all, want the last step", m.sel)
	}
	if v := m.View(); !strings.Contains(v, "✓ 2") || !strings.Contains(v, "· 0 to run") {
		t.Errorf("sidebar totals:\n%s", v)
	}
}

func TestModelStop(t *testing.T) {
	block := &Step{Group: "run", Title: "slow", What: "w", Run: func(ctx context.Context, emit Emit) Result {
		<-ctx.Done()
		return Result{OK: true, Text: "never shown"}
	}}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), []*Step{block})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	press(m, "enter")
	press(m, "esc")
	if m.cur >= 0 || m.state[0].result == nil || m.state[0].result.OK {
		t.Fatalf("esc did not stop the step: %+v", m.state[0])
	}
	// The late doneMsg of the stopped run must not overwrite the stop note.
	select {
	case msg := <-m.ch:
		m.Update(msg)
	case <-time.After(2 * time.Second):
		t.Fatal("stopped step never returned")
	}
	if m.state[0].result.Text != "stopped before it finished." {
		t.Errorf("result replaced by the stopped run: %q", m.state[0].result.Text)
	}
}

func TestReportAfterQuit(t *testing.T) {
	gpu := &Step{Group: "gpu", Title: "GPU: the same work inside gvx", What: "w", Run: func(ctx context.Context, emit Emit) Result {
		emit(KindOut, "  round 1: host 86.4, gvx 87.2 TFLOPS")
		return Result{OK: true, Text: "same speed"}
	}}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), []*Step{fakeStep("run", "one", true), fakeStep("run", "two", false), gpu})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	press(m, "enter")
	drain(t, m)
	press(m, "down")
	press(m, "down")
	press(m, "enter")
	drain(t, m)
	got := m.report()
	for _, want := range []string{" 1 ok    one: one done", " 3 ok    GPU: the same work inside gvx: same speed", "round 1: host 86.4, gvx 87.2 TFLOPS"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "two") {
		t.Errorf("report lists a demo that did not run:\n%s", got)
	}
}

func TestNoDockerAndLongSidebar(t *testing.T) {
	nd := &Step{Group: "project", Title: "Compare", What: "w", Run: func(context.Context, Emit) Result { return ok("%s", noDockerText) }}
	steps := []*Step{nd}
	for _, g := range []string{"run", "limits", "isolation", "docker", "perf", "gpu"} {
		for i := 0; i < 4; i++ {
			steps = append(steps, fakeStep(g, g+" step", true))
		}
	}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), steps)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	press(m, "enter")
	drain(t, m)
	v := m.View()
	if r := m.state[0].result; r == nil || !r.OK || r.Text != noDockerText || !strings.Contains(v, "Result: Docker is not provisioned") {
		t.Errorf("no-Docker result:\n%s", v)
	}
	if h := strings.Count(v, "\n") + 1; h > 24 {
		t.Errorf("view is %d lines in a 24-line terminal:\n%s", h, v)
	}
	for i := 0; i < 24; i++ {
		press(m, "down")
	}
	if v := m.View(); !strings.Contains(v, "25 gpu step") {
		t.Errorf("sidebar does not follow the selection to the last step:\n%s", v)
	}
}

func TestStatusLineIsReplaced(t *testing.T) {
	st := &Step{Group: "gpu", Title: "rounds", What: "w", Run: func(ctx context.Context, emit Emit) Result {
		emit(KindStatus, "  round 1 of 3: host running (1 of 3)...")
		emit(KindStatus, "  round 1 of 3: host 84.5, systrap running (2 of 3)...")
		emit(KindOut, "  round 1: host 84.5, systrap 84.2 TFLOPS")
		return Result{OK: true, Text: "done"}
	}}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), []*Step{st})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	press(m, "enter")
	drain(t, m)
	lines := m.state[0].lines
	if len(lines) != 1 || lines[0].kind != KindOut {
		t.Fatalf("status lines were kept: %+v", lines)
	}
	if strings.Contains(m.View(), "running (") {
		t.Error("a status line is still shown after the step finished")
	}
}
