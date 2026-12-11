package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var (
	stTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	stLabel  = lipgloss.NewStyle().Bold(true)
	stCmd    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stOK     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2"))
	stNote   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3"))
	stHelp   = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stSel    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	stBox    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("8")).Padding(0, 1)
	stRunner = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
)

type line struct {
	kind LineKind
	text string
}

// stepState is what one step has shown so far.
type stepState struct {
	lines   []line
	result  *Result
	running bool
	run     int // id of the latest run, to drop messages from older ones
}

type lineMsg struct {
	step, run int
	l         line
}
type doneMsg struct {
	step, run int
	r         Result
}

type screen int

const (
	scrMenu screen = iota
	scrStep
	scrSummary
)

type menuItem struct {
	label, group string
}

type model struct {
	env    *Env
	all    []*Step
	steps  []*Step // the steps of the chosen group
	state  map[*Step]*stepState
	idx    int
	scr    screen
	menu   []menuItem
	cursor int
	vp     viewport.Model
	w, h   int
	ch     chan tea.Msg
	runs   int
	follow bool
}

func newModel(e *Env, steps []*Step) *model {
	m := &model{env: e, all: steps, state: map[*Step]*stepState{}, ch: make(chan tea.Msg, 256), follow: true}
	m.menu = append(m.menu, menuItem{"All demos, in order", ""})
	seen := map[string]bool{}
	names := map[string]string{
		"run":     "Start, startup time, nothing left running",
		"limits":  "CPU and memory limits",
		"project": "Your user and groups on project trees",
		"gpu":     "NVIDIA GPU inside the sandbox",
	}
	for _, s := range steps {
		if !seen[s.Group] {
			seen[s.Group] = true
			m.menu = append(m.menu, menuItem{names[s.Group], s.Group})
		}
	}
	for _, s := range steps {
		m.state[s] = &stepState{}
	}
	return m
}

func (m *model) Init() tea.Cmd { return m.wait() }

// wait delivers the next message from running steps.
func (m *model) wait() tea.Cmd {
	return func() tea.Msg { return <-m.ch }
}

func (m *model) start() tea.Cmd {
	s := m.steps[m.idx]
	st := m.state[s]
	m.runs++
	id, step := m.runs, m.idx
	*st = stepState{running: true, run: id}
	m.follow = true
	ctx := m.env.Begin()
	go func() {
		r := s.Run(ctx, func(k LineKind, t string) { m.ch <- lineMsg{step, id, line{k, t}} })
		m.ch <- doneMsg{step, id, r}
	}()
	return nil
}

func (m *model) open(i int) tea.Cmd {
	m.idx = i
	m.scr = scrStep
	m.refresh()
	if st := m.state[m.steps[i]]; !st.running && st.result == nil {
		return m.start()
	}
	return nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.vp = viewport.New(m.w, max(m.h-m.chrome(), 3))
		m.refresh()
		return m, nil
	case lineMsg:
		if msg.step < len(m.steps) {
			if st := m.state[m.steps[msg.step]]; st.run == msg.run {
				st.lines = append(st.lines, msg.l)
				if msg.step == m.idx {
					m.refresh()
				}
			}
		}
		return m, m.wait()
	case doneMsg:
		if msg.step < len(m.steps) {
			if st := m.state[m.steps[msg.step]]; st.run == msg.run {
				r := msg.r
				st.result, st.running = &r, false
				if msg.step == m.idx {
					m.refresh()
				}
			}
		}
		return m, m.wait()
	case tea.KeyMsg:
		return m, m.key(msg.String())
	}
	var cmd tea.Cmd
	m.vp, cmd = m.vp.Update(msg)
	return m, cmd
}

func (m *model) key(k string) tea.Cmd {
	if k == "ctrl+c" || k == "q" {
		m.env.Cancel()
		return tea.Quit
	}
	switch m.scr {
	case scrMenu:
		switch k {
		case "up", "k":
			m.cursor = max(m.cursor-1, 0)
		case "down", "j":
			m.cursor = min(m.cursor+1, len(m.menu)-1)
		case "enter", " ", "right", "l":
			g := m.menu[m.cursor].group
			m.steps = nil
			for _, s := range m.all {
				if g == "" || s.Group == g {
					m.steps = append(m.steps, s)
				}
			}
			return m.open(0)
		}
	case scrStep:
		switch k {
		case "right", "l", "n", "enter", " ":
			if m.idx+1 < len(m.steps) {
				return m.open(m.idx + 1)
			}
			m.scr = scrSummary
			m.refresh()
		case "left", "h", "p":
			if m.idx > 0 {
				return m.open(m.idx - 1)
			}
		case "r":
			return m.start()
		case "m", "esc":
			m.scr = scrMenu
		case "s":
			m.scr = scrSummary
			m.refresh()
		case "up", "k", "down", "j", "pgup", "pgdown", "home", "end":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(tea.KeyMsg(keyOf(k)))
			m.follow = m.vp.AtBottom()
			return cmd
		}
	case scrSummary:
		switch k {
		case "left", "h", "p":
			return m.open(len(m.steps) - 1)
		case "m", "esc", "enter":
			m.scr = scrMenu
		}
	}
	return nil
}

func keyOf(k string) tea.Key {
	switch k {
	case "up", "k":
		return tea.Key{Type: tea.KeyUp}
	case "down", "j":
		return tea.Key{Type: tea.KeyDown}
	case "pgup":
		return tea.Key{Type: tea.KeyPgUp}
	case "pgdown":
		return tea.Key{Type: tea.KeyPgDown}
	case "home":
		return tea.Key{Type: tea.KeyHome}
	}
	return tea.Key{Type: tea.KeyEnd}
}

// chrome is the number of lines around the scrolling output of a step.
func (m *model) chrome() int { return 4 + len(m.whatLines()) + 2 }

func (m *model) whatLines() []string {
	if m.scr != scrStep || len(m.steps) == 0 {
		return nil
	}
	w := max(m.w-6, 20)
	return strings.Split(lipgloss.NewStyle().Width(w).Render(stLabel.Render("What this shows: ")+m.steps[m.idx].What), "\n")
}

// refresh rebuilds the scrolling area for the current screen.
func (m *model) refresh() {
	if m.w == 0 {
		return
	}
	m.vp.Height = max(m.h-m.chrome(), 3)
	m.vp.Width = m.w
	var b strings.Builder
	wrap := lipgloss.NewStyle().Width(max(m.w-2, 20))
	switch m.scr {
	case scrStep:
		st := m.state[m.steps[m.idx]]
		for _, l := range st.lines {
			switch l.kind {
			case KindCmd:
				b.WriteString(wrap.Render(stCmd.Render(l.text)))
			default:
				b.WriteString(wrap.Render(l.text))
			}
			b.WriteByte('\n')
		}
		if st.running {
			b.WriteString(stRunner.Render("running..."))
		} else if st.result != nil {
			b.WriteByte('\n')
			b.WriteString(wrap.Render(resultLine(*st.result)))
		}
	case scrSummary:
		b.WriteString(stTitle.Render("Summary") + "\n\n")
		for _, s := range m.steps {
			st := m.state[s]
			switch {
			case st.result != nil:
				b.WriteString(wrap.Render(resultLine(*st.result)))
			case st.running:
				b.WriteString(stRunner.Render(s.Title + ": still running"))
			default:
				b.WriteString(stHelp.Render(s.Title + ": not run yet"))
			}
			b.WriteString("\n")
		}
	}
	m.vp.SetContent(b.String())
	if m.follow {
		m.vp.GotoBottom()
	}
}

func resultLine(r Result) string {
	if r.OK {
		return stOK.Render("Result: ") + r.Text
	}
	return stNote.Render("Note: ") + r.Text
}

func (m *model) View() string {
	if m.w == 0 {
		return ""
	}
	switch m.scr {
	case scrMenu:
		var b strings.Builder
		b.WriteString(stTitle.Render("gvx demos") + "\n\n")
		b.WriteString("Short demos of rungvx, the gVisor sandbox runner: what it does, the\ncommand it runs, the live output, and what it shows.\n\n")
		for i, it := range m.menu {
			cur, st := "  ", lipgloss.NewStyle()
			if i == m.cursor {
				cur, st = "> ", stSel
			}
			b.WriteString(cur + st.Render(it.label) + "\n")
		}
		b.WriteString("\n" + stHelp.Render("up/down choose · enter start · q quit"))
		return stBox.Width(max(m.w-2, 20)).Render(b.String())
	case scrSummary:
		return m.vp.View() + "\n" + stHelp.Render("left back · m menu · q quit")
	}
	s := m.steps[m.idx]
	head := stTitle.Render(fmt.Sprintf("%d/%d  %s", m.idx+1, len(m.steps), s.Title))
	what := strings.Join(m.whatLines(), "\n")
	help := "right next · left back · r rerun · up/down scroll · s summary · m menu · q quit"
	if m.idx+1 == len(m.steps) {
		help = "right summary · left back · r rerun · up/down scroll · m menu · q quit"
	}
	return head + "\n\n" + what + "\n" + strings.Repeat("─", max(m.w, 1)) + "\n" + m.vp.View() + "\n" + stHelp.Render(help)
}
