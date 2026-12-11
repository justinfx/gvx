package main

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// drain feeds messages from running steps back into the model until every
// step of the chosen group has a result.
func drain(t *testing.T, m *model) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		done := true
		for _, s := range m.steps {
			if m.state[s].running {
				done = false
			}
		}
		if done {
			return
		}
		select {
		case msg := <-m.ch:
			m.Update(msg)
		case <-deadline:
			t.Fatal("steps did not finish")
		}
	}
}

func key(m *model, k string) {
	switch k {
	case "enter":
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	case "right":
		m.Update(tea.KeyMsg{Type: tea.KeyRight})
	default:
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	}
}

func TestModelWalksStepsAndSummary(t *testing.T) {
	mk := func(title string, okv bool) *Step {
		return &Step{Group: "run", Title: title, What: "shows " + title, Run: func(ctx context.Context, emit Emit) Result {
			emit(KindCmd, "$ echo "+title)
			emit(KindOut, "out of "+title)
			return Result{okv, title + " done"}
		}}
	}
	gpu := &Step{Group: "gpu", Title: "gpu", What: "g", Run: func(context.Context, Emit) Result { return Result{true, "gpu done"} }}
	m := newModel(newEnv(&Config{EvalDir: "/e"}), []*Step{mk("one", true), mk("two", false), gpu})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if len(m.menu) != 3 {
		t.Fatalf("menu has %d items, want all + 2 groups", len(m.menu))
	}

	key(m, "j") // the "run" group
	key(m, "enter")
	if m.scr != scrStep || len(m.steps) != 2 {
		t.Fatalf("screen %v with %d steps", m.scr, len(m.steps))
	}
	drain(t, m)
	v := m.View()
	for _, want := range []string{"1/2  one", "What this shows:", "$ echo one", "out of one", "Result: one done"} {
		if !strings.Contains(v, want) {
			t.Errorf("step view lacks %q:\n%s", want, v)
		}
	}

	key(m, "right")
	drain(t, m)
	if v := m.View(); !strings.Contains(v, "Note: two done") {
		t.Errorf("second step view:\n%s", v)
	}

	key(m, "right")
	if m.scr != scrSummary {
		t.Fatalf("after the last step: screen %v", m.scr)
	}
	v = m.View()
	if !strings.Contains(v, "Result: one done") || !strings.Contains(v, "Note: two done") || strings.Contains(v, "gpu done") {
		t.Errorf("summary:\n%s", v)
	}

	key(m, "m")
	if m.scr != scrMenu {
		t.Fatal("m did not return to the menu")
	}
}
