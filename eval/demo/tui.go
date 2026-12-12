package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	cAccent = lipgloss.AdaptiveColor{Light: "#5A4FCF", Dark: "#9D8CFF"}
	cMuted  = lipgloss.AdaptiveColor{Light: "#8A8A8A", Dark: "#6C6C6C"}
	cOK     = lipgloss.AdaptiveColor{Light: "#1A7F37", Dark: "#56D364"}
	cNote   = lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#E3B341"}
	cCmd    = lipgloss.AdaptiveColor{Light: "#0969DA", Dark: "#79C0FF"}

	stBrand   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent).Padding(0, 1)
	stTitle   = lipgloss.NewStyle().Bold(true).Foreground(cAccent)
	stLabel   = lipgloss.NewStyle().Bold(true)
	stWhat    = lipgloss.NewStyle().Italic(true).Border(lipgloss.ThickBorder(), false, false, false, true).BorderForeground(cAccent).PaddingLeft(1)
	stCmd     = lipgloss.NewStyle().Foreground(cCmd)
	stOK      = lipgloss.NewStyle().Bold(true).Foreground(cOK)
	stNote    = lipgloss.NewStyle().Bold(true).Foreground(cNote)
	stHelp    = lipgloss.NewStyle().Foreground(cMuted)
	stKey     = lipgloss.NewStyle().Bold(true)
	stGroup   = lipgloss.NewStyle().Bold(true).Foreground(cMuted)
	stSel     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent)
	stNum     = lipgloss.NewStyle().Foreground(cMuted).Faint(true).Width(2).Align(lipgloss.Right)
	stNumSel  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent).Width(2).Align(lipgloss.Right)
	stBadge   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent).Padding(0, 1)
	stRunning = lipgloss.NewStyle().Foreground(cNote)
	stPanel   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cMuted).Padding(0, 1)
	stResult  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
)

var groupNames = map[string]string{
	"run":       "Start and startup",
	"limits":    "Limits",
	"isolation": "Isolation",
	"docker":    "Like docker run",
	"perf":      "Performance",
	"project":   "You on the project tree",
	"gpu":       "GPU",
	"eph":       "Ephemeral testing",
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
	spin  spinner.Model
	w, h  int
	ch    chan tea.Msg
	runs  int
	stick bool // keep the output scrolled to the end

	sel2    selection // mouse selection in the output panel
	plain   []string  // the output panel's lines without styling
	flash   string    // short status shown in the help line
	flashID int
}

const sideWidth = 34

func newModel(e *Env, steps []*Step) *model {
	m := &model{env: e, steps: steps, ch: make(chan tea.Msg, 256), cur: -1, stick: true}
	m.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(stRunning))
	for range steps {
		m.state = append(m.state, &stepState{})
	}
	return m
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.wait(), m.spin.Tick) }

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
		m.sel2 = selection{}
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
	r := Result{OK: false, Text: "stopped before it finished."}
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
		m.refresh()
		return m, nil
	case lineMsg:
		if st := m.state[msg.step]; st.run == msg.run {
			if n := len(st.lines); n > 0 && st.lines[n-1].kind == KindStatus {
				st.lines = st.lines[:n-1]
			}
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
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		if m.cur >= 0 {
			m.refresh()
		}
		return m, cmd
	case tea.KeyMsg:
		return m, m.key(msg)
	case tea.MouseMsg:
		cmd := m.mouse(msg)
		m.refresh()
		return m, cmd
	case flashMsg:
		if msg.id == m.flashID {
			m.flash = ""
		}
		return m, nil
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
		m.sel2 = selection{}
	case "down", "j", "tab":
		m.sel = min(m.sel+1, len(m.steps)-1)
		m.stick = true
		m.sel2 = selection{}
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
		if m.sel2.active {
			m.sel2 = selection{}
			break
		}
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

func (m *model) icon(st *stepState) string {
	switch {
	case st.running:
		return m.spin.View()
	case st.result == nil:
		return stHelp.Render("·")
	case st.result.OK:
		return stOK.Render("✓")
	}
	return stNote.Render("!")
}

// sidebar lists every step under its group, with its status.
func (m *model) sidebar(height int) string {
	inner := sideWidth - 4
	// The demo list: a line per step and per group heading, with a blank
	// line before each group when everything fits.
	type row struct {
		text string
		step int // -1 for headings and blanks
	}
	build := func(blanks bool) []row {
		var rows []row
		group := ""
		for i, s := range m.steps {
			if s.Group != group {
				group = s.Group
				if blanks && i > 0 {
					rows = append(rows, row{"", -1})
				}
				rows = append(rows, row{stGroup.Render(strings.ToUpper(groupNames[group])), -1})
			}
			name := s.Short
			if name == "" {
				name = s.Title
			}
			w := inner - 5 // icon, space, number, space
			if lipgloss.Width(name) > w {
				name = name[:w-1] + "…"
			}
			num, label := stNum.Render(fmt.Sprint(i+1)), " "+name
			if i == m.sel {
				num, label = stNumSel.Render(fmt.Sprint(i+1)), stSel.Width(w+1).Render(" "+name)
			}
			rows = append(rows, row{m.icon(m.state[i]) + " " + num + label, i})
		}
		return rows
	}
	avail := max(height-2-4, 3) // border, then title, blank, blank, totals
	rows := build(true)
	if len(rows) > avail {
		rows = build(false)
	}
	// Still too long: show a window that keeps the selection in view.
	if len(rows) > avail {
		at := 0
		for i, r := range rows {
			if r.step == m.sel {
				at = i
			}
		}
		start := min(max(at-avail/2, 0), len(rows)-avail)
		rows = rows[start : start+avail]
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
	var b strings.Builder
	b.WriteString(stBrand.Render("gvx demos") + "\n\n")
	for _, r := range rows {
		b.WriteString(r.text + "\n")
	}
	b.WriteString("\n" + stOK.Render(fmt.Sprintf("✓ %d", okN)) + "  " + stNote.Render(fmt.Sprintf("! %d", noteN)) + "  " + stHelp.Render(fmt.Sprintf("· %d to run", todo)))
	return stPanel.Width(sideWidth - 2).Height(height - 2).MaxHeight(height).Render(b.String())
}

// detailHeader is the fixed top of the right panel.
func (m *model) detailHeader(width int) string {
	s := m.steps[m.sel]
	wrap := lipgloss.NewStyle().Width(width)
	_ = wrap
	return stBadge.Render(fmt.Sprintf("%d/%d", m.sel+1, len(m.steps))) + " " + stTitle.Render(s.Title) + "\n\n" +
		stWhat.Width(width-2).Render(stLabel.Render("What this shows: ")+s.What) + "\n"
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
		prevBlank := true
		for i, l := range st.lines {
			if l.kind == KindCmd {
				// A blank line before a command, unless a heading line
				// ("On the host:") introduces it.
				if !prevBlank && (i == 0 || st.lines[i-1].kind != KindSay) {
					b.WriteString("\n")
				}
				// Wrapped lines hang under the command, after the prompt.
				body := lipgloss.NewStyle().Width(rw - 2).Render(strings.TrimPrefix(l.text, "$ "))
				body = strings.ReplaceAll(body, "\n", "\n  ")
				b.WriteString(stCmd.Render("❯ "+body) + "\n")
				prevBlank = false
				continue
			}
			if l.kind == KindSay && l.text != "" && i > 0 && st.lines[i-1].kind != KindSay {
				b.WriteString("\n")
			}
			if l.kind == KindStatus {
				b.WriteString(stRunning.Render(wrap.Render(l.text)) + "\n")
				prevBlank = false
				continue
			}
			b.WriteString(wrap.Render(l.text) + "\n")
			prevBlank = l.text == ""
		}
		if st.running {
			if n := len(st.lines); n > 0 && st.lines[n-1].kind == KindStatus {
				b.WriteString(m.spin.View() + stRunning.Render(" (esc stops)"))
			} else {
				b.WriteString(m.spin.View() + stRunning.Render(" running... (esc stops)"))
			}
		} else if st.result != nil {
			b.WriteString("\n" + resultBox(*st.result, rw))
		}
	}
	content := strings.TrimRight(b.String(), "\n")
	m.plain = strings.Split(ansi.Strip(content), "\n")
	m.vp.SetContent(m.highlight(content))
	if m.stick {
		m.vp.GotoBottom()
	}
}

// report is the plain text left in the terminal after the TUI closes: every
// demo that ran, with its result, so it can be read and copied afterwards.
func (m *model) report() string {
	var b strings.Builder
	for i, s := range m.steps {
		st := m.state[i]
		if st.result == nil {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("gvx demo results\n")
		}
		mark := "ok  "
		if !st.result.OK {
			mark = "note"
		}
		text := strings.ReplaceAll(st.result.Text, "\n", "\n          ")
		fmt.Fprintf(&b, "%2d %s  %s: %s\n", i+1, mark, s.Title, text)
		for _, l := range st.lines {
			if strings.HasPrefix(l.text, "  round ") || strings.HasPrefix(l.text, "  host: ") || strings.HasPrefix(l.text, "  gvx:  ") {
				b.WriteString("          " + strings.TrimSpace(l.text) + "\n")
			}
		}
	}
	return b.String()
}

func resultBox(r Result, width int) string {
	c := cOK
	if !r.OK {
		c = cNote
	}
	return stResult.BorderForeground(c).Width(width - 2).Render(resultLine(r))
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
	var help []string
	for _, kv := range [][2]string{{"↑/↓", "choose"}, {"enter", "run"}, {"a", "run all"}, {"esc", "stop"}, {"drag", "copy"}, {"q", "quit"}} {
		help = append(help, stKey.Render(kv[0])+" "+stHelp.Render(kv[1]))
	}
	foot := strings.Join(help, stHelp.Render("  ·  "))
	if m.flash != "" {
		foot = stOK.Render("✓ "+m.flash) + stHelp.Render("  ·  ") + foot
	}
	return body + "\n " + foot
}
