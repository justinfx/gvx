package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var (
	stTitle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	stLabel   = lipgloss.NewStyle().Bold(true)
	stCmd     = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stOK      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2"))
	stNote    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3"))
	stHelp    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stGroup   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("8"))
	stSel     = lipgloss.NewStyle().Bold(true).Reverse(true)
	stRunning = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	stPanel   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("8")).Padding(0, 1)
)

var groupNames = map[string]string{
	"run":     "Start and startup",
	"limits":  "Limits",
	"project": "You on project trees",
	"gpu":     "GPU",
}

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

type model struct {
	env   *Env
	steps []*Step
	state []*stepState
	sel   int
	queue []int // steps waiting to run after the current one ("a")
	cur   int   // running step, or -1
	vp    viewport.Model
	w, h  int
	ch    chan tea.Msg
	runs  int
	stick bool // keep the output scrolled to the end
}

const sideWidth = 34

func newModel(e *Env, steps []*Step) *model {
	m := &model{env: e, steps: steps, ch: make(chan tea.Msg, 256), cur: -1, stick: true}
	for range steps {
		m.state = append(m.state, &stepState{})
	}
	return m
}

func (m *model) Init() tea.Cmd { return m.wait() }

// wait delivers the next message from the running step.
func (m *model) wait() tea.Cmd {
	return func() tea.Msg { return <-m.ch }
}

// start runs step i, stopping whatever runs now.
func (m *model) start(i int) {
	if m.cur >= 0 && m.cur != i {
		m.stop(false)
	}
	s, st := m.steps[i], m.state[i]
	m.runs++
	id := m.runs
	*st = stepState{running: true, run: id}
	m.cur = i
	if i == m.sel {
		m.stick = true
	}
	ctx := m.env.Begin()
	go func() {
		r := s.Run(ctx, func(k LineKind, t string) { m.ch <- lineMsg{i, id, line{k, t}} })
		m.ch <- doneMsg{i, id, r}
	}()
}

// stop cancels the running step; with all set it also drops the queue.
func (m *model) stop(all bool) {
	if all {
		m.queue = nil
	}
	if m.cur < 0 {
		return
	}
	m.env.Cancel()
	st := m.state[m.cur]
	st.running = false
	st.run = -1
	r := Result{false, "stopped before it finished."}
	st.result = &r
	m.cur = -1
}

// next starts the first queued step.
func (m *model) next() {
	if len(m.queue) == 0 {
		return
	}
	i := m.queue[0]
	m.queue = m.queue[1:]
	m.sel = i
	m.start(i)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.vp = viewport.New(1, 1)
		m.vp.MouseWheelEnabled = true
		m.refresh()
		return m, nil
	case lineMsg:
		if st := m.state[msg.step]; st.run == msg.run {
			st.lines = append(st.lines, msg.l)
			if msg.step == m.sel {
				m.refresh()
			}
		}
		return m, m.wait()
	case doneMsg:
		if st := m.state[msg.step]; st.run == msg.run {
			r := msg.r
			st.result, st.running = &r, false
			m.cur = -1
			m.next()
			m.refresh()
		}
		return m, m.wait()
	case tea.MouseMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.stick = m.vp.AtBottom()
		return m, cmd
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyMsg) tea.Cmd {
	switch k.String() {
	case "ctrl+c", "q":
		m.stop(true)
		return tea.Quit
	case "up", "k":
		m.sel = max(m.sel-1, 0)
		m.stick = true
	case "down", "j", "tab":
		m.sel = min(m.sel+1, len(m.steps)-1)
		m.stick = true
	case "enter", " ", "r":
		m.queue = nil
		m.start(m.sel)
	case "a":
		m.queue = nil
		for i, st := range m.state {
			if st.result == nil && !st.running {
				m.queue = append(m.queue, i)
			}
		}
		if m.cur < 0 {
			m.next()
		}
	case "esc", "s":
		m.stop(true)
	case "pgup", "pgdown", "home", "end", "ctrl+u", "ctrl+d":
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(k)
		m.stick = m.vp.AtBottom()
		m.refresh()
		return cmd
	}
	m.refresh()
	return nil
}

func icon(st *stepState) string {
	switch {
	case st.running:
		return stRunning.Render("◐")
	case st.result == nil:
		return stHelp.Render("·")
	case st.result.OK:
		return stOK.Render("✓")
	}
	return stNote.Render("!")
}

// sidebar lists every step under its group, with its status.
func (m *model) sidebar(height int) string {
	var b strings.Builder
	b.WriteString(stTitle.Render("gvx demos") + "\n")
	group := ""
	inner := sideWidth - 4
	for i, s := range m.steps {
		if s.Group != group {
			group = s.Group
			b.WriteString("\n" + stGroup.Render(strings.ToUpper(groupNames[group])) + "\n")
		}
		label := fmt.Sprintf("%2d %s", i+1, s.Title)
		if lipgloss.Width(label) > inner-2 {
			label = label[:inner-3] + "…"
		}
		if i == m.sel {
			label = stSel.Render(label)
		}
		b.WriteString(icon(m.state[i]) + " " + label + "\n")
	}
	var okN, noteN, todo int
	for _, st := range m.state {
		switch {
		case st.result == nil:
			todo++
		case st.result.OK:
			okN++
		default:
			noteN++
		}
	}
	b.WriteString("\n" + stOK.Render(fmt.Sprintf("✓ %d", okN)) + "  " + stNote.Render(fmt.Sprintf("! %d", noteN)) + "  " + stHelp.Render(fmt.Sprintf("· %d to run", todo)))
	return stPanel.Width(sideWidth - 2).Height(height - 2).Render(b.String())
}

// detailHeader is the fixed top of the right panel.
func (m *model) detailHeader(width int) string {
	s := m.steps[m.sel]
	wrap := lipgloss.NewStyle().Width(width)
	return stTitle.Render(fmt.Sprintf("%d. %s", m.sel+1, s.Title)) + "\n\n" +
		wrap.Render(stLabel.Render("What this shows: ")+s.What) + "\n"
}

// refresh sizes the output viewport and fills it with the selected step.
func (m *model) refresh() {
	if m.w == 0 {
		return
	}
	rw := max(m.w-sideWidth-4, 20)
	header := m.detailHeader(rw)
	m.vp.Width = rw
	m.vp.Height = max(m.h-3-lipgloss.Height(header)-1, 3)

	st := m.state[m.sel]
	wrap := lipgloss.NewStyle().Width(rw)
	var b strings.Builder
	switch {
	case !st.running && st.result == nil && len(st.lines) == 0:
		b.WriteString(stHelp.Render("Not run yet. Press enter to run this demo, or a to run all of them."))
	default:
		for _, l := range st.lines {
			t := l.text
			if l.kind == KindCmd {
				t = stCmd.Render(t)
			}
			b.WriteString(wrap.Render(t) + "\n")
		}
		if st.running {
			b.WriteString(stRunning.Render("running... (esc stops)"))
		} else if st.result != nil {
			b.WriteString("\n" + wrap.Render(resultLine(*st.result)))
		}
	}
	m.vp.SetContent(b.String())
	if m.stick {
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
	h := m.h - 1
	rw := max(m.w-sideWidth-4, 20)
	right := stPanel.Width(rw + 2).Height(h - 2).Render(m.detailHeader(rw) + "\n" + m.vp.View())
	body := lipgloss.JoinHorizontal(lipgloss.Top, m.sidebar(h), right)
	help := "↑/↓ choose · enter run · a run all · esc stop · pgup/pgdn scroll · q quit"
	return body + "\n" + stHelp.Render(help)
}
