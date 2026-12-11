package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Mouse selection inside the output panel. Positions are in content
// coordinates: line index in the viewport's content, display column.
type pos struct{ line, col int }

func (a pos) before(b pos) bool { return a.line < b.line || a.line == b.line && a.col < b.col }

type selection struct {
	active    bool // a range is highlighted
	dragging  bool
	anchor    pos
	cursor    pos
	lastClick time.Time
	lastPos   pos
	clicks    int
}

// ordered returns the selection's start and end, end exclusive in columns.
func (s selection) ordered() (pos, pos) {
	if s.cursor.before(s.anchor) {
		return s.cursor, s.anchor
	}
	return s.anchor, s.cursor
}

type flashMsg struct{ id int }

// clipboard copies text; tests replace it.
var clipboard = copyText

var stSelText = lipgloss.NewStyle().Reverse(true)

// outputOrigin is the screen cell of the output viewport's top left.
func (m *model) outputOrigin() (x, y int) {
	rw := max(m.w-sideWidth-4, 20)
	// Sidebar, then the right panel's border and padding; the header sits
	// under the top border and is followed by the viewport.
	return sideWidth + 2, 1 + lipgloss.Height(m.detailHeader(rw))
}

// contentPos maps a screen cell to a content position, clamped to the
// viewport, and reports whether the cell is inside the viewport.
func (m *model) contentPos(x, y int) (pos, bool) {
	ox, oy := m.outputOrigin()
	in := x >= ox && x < ox+m.vp.Width && y >= oy && y < oy+m.vp.Height
	cx := min(max(x-ox, 0), m.vp.Width)
	cy := min(max(y-oy, 0), m.vp.Height-1)
	return pos{m.vp.YOffset + cy, cx}, in
}

func (m *model) mouse(msg tea.MouseMsg) tea.Cmd {
	switch {
	case msg.Button == tea.MouseButtonWheelUp:
		m.vp.ScrollUp(3)
		m.stick = m.vp.AtBottom()
		return nil
	case msg.Button == tea.MouseButtonWheelDown:
		m.vp.ScrollDown(3)
		m.stick = m.vp.AtBottom()
		return nil
	}
	p, in := m.contentPos(msg.X, msg.Y)
	s := &m.sel2
	switch msg.Action {
	case tea.MouseActionPress:
		if msg.Button != tea.MouseButtonLeft {
			return nil
		}
		if !in {
			s.active, s.dragging = false, false
			m.refresh()
			return nil
		}
		now := time.Now()
		if now.Sub(s.lastClick) < 400*time.Millisecond && p == s.lastPos {
			s.clicks++
		} else {
			s.clicks = 1
		}
		s.lastClick, s.lastPos = now, p
		switch s.clicks {
		case 1:
			s.anchor, s.cursor, s.dragging, s.active = p, p, true, false
		case 2:
			a, b := wordAt(m.plainLine(p.line), p.col)
			s.anchor, s.cursor, s.active, s.dragging = pos{p.line, a}, pos{p.line, b}, true, false
			m.refresh()
			return m.copySelection()
		default:
			s.anchor, s.cursor = pos{p.line, 0}, pos{p.line, ansi.StringWidth(m.plainLine(p.line))}
			s.active, s.dragging = true, false
			m.refresh()
			return m.copySelection()
		}
	case tea.MouseActionMotion:
		if !s.dragging {
			return nil
		}
		// Dragging past the top or bottom scrolls.
		_, oy := m.outputOrigin()
		if msg.Y < oy {
			m.vp.ScrollUp(1)
		} else if msg.Y >= oy+m.vp.Height {
			m.vp.ScrollDown(1)
		}
		m.stick = false
		p, _ = m.contentPos(msg.X, msg.Y)
		s.cursor = p
		s.active = s.cursor != s.anchor
		m.refresh()
	case tea.MouseActionRelease:
		if !s.dragging {
			return nil
		}
		s.dragging = false
		if s.active {
			return m.copySelection()
		}
	}
	return nil
}

func (m *model) plainLine(i int) string {
	if i < 0 || i >= len(m.plain) {
		return ""
	}
	return m.plain[i]
}

// wordAt returns the columns of the non-space run around col.
func wordAt(s string, col int) (int, int) {
	r := []rune(s)
	if col >= len(r) {
		return col, col
	}
	isSpace := func(c rune) bool { return c == ' ' || c == '\t' }
	a, b := col, col
	for a > 0 && !isSpace(r[a-1]) {
		a--
	}
	for b < len(r) && !isSpace(r[b]) {
		b++
	}
	return ansi.StringWidth(string(r[:a])), ansi.StringWidth(string(r[:b]))
}

// selectedText is the plain text under the selection, trailing spaces
// trimmed from each line.
func (m *model) selectedText() string {
	if !m.sel2.active {
		return ""
	}
	a, b := m.sel2.ordered()
	var out []string
	for i := a.line; i <= b.line && i < len(m.plain); i++ {
		l := m.plain[i]
		from, to := 0, ansi.StringWidth(l)
		if i == a.line {
			from = a.col
		}
		if i == b.line {
			to = min(b.col, to)
		}
		if from > to {
			from = to
		}
		out = append(out, strings.TrimRight(ansi.Cut(l, from, to), " "))
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// highlight returns the content with the selection drawn in reverse video.
// Selected lines lose their colors, which keeps the column math simple.
func (m *model) highlight(content string) string {
	if !m.sel2.active {
		return content
	}
	a, b := m.sel2.ordered()
	lines := strings.Split(content, "\n")
	for i := a.line; i <= b.line && i < len(lines); i++ {
		l := m.plainLine(i)
		w := ansi.StringWidth(l)
		from, to := 0, w
		if i == a.line {
			from = min(a.col, w)
		}
		if i == b.line {
			to = min(b.col, w)
		}
		if from > to {
			from = to
		}
		lines[i] = ansi.Cut(l, 0, from) + stSelText.Render(ansi.Cut(l, from, to)) + ansi.Cut(l, to, w)
	}
	return strings.Join(lines, "\n")
}

// copySelection puts the selection on the clipboard and flashes the outcome.
func (m *model) copySelection() tea.Cmd {
	text := m.selectedText()
	if text == "" {
		return nil
	}
	n := strings.Count(text, "\n") + 1
	via := clipboard(text)
	if len(via) == 0 {
		return m.setFlash("no clipboard available (OSC 52 sent; install wl-copy, xclip or xsel)")
	}
	unit := "lines"
	if n == 1 {
		unit = "line"
	}
	return m.setFlash(fmt.Sprintf("copied %d %s (%s)", n, unit, strings.Join(via, ", ")))
}

func (m *model) setFlash(s string) tea.Cmd {
	m.flashID++
	id := m.flashID
	m.flash = s
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg { return flashMsg{id} })
}

// copyText sends text to every clipboard it can reach: OSC 52 through the
// terminal, then the desktop's own tool. It returns the tools that worked;
// OSC 52 is not listed because the terminal gives no answer.
func copyText(text string) []string {
	writeOSC52(text)
	var tools [][]string
	switch {
	case runtime.GOOS == "darwin":
		tools = append(tools, []string{"pbcopy"})
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			tools = append(tools, []string{"wl-copy"})
		}
		if os.Getenv("DISPLAY") != "" {
			tools = append(tools, []string{"xclip", "-selection", "clipboard"}, []string{"xsel", "--clipboard", "--input"})
		}
	}
	var ok []string
	for _, t := range tools {
		if _, err := exec.LookPath(t[0]); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cmd := exec.CommandContext(ctx, t[0], t[1:]...)
		cmd.Stdin = strings.NewReader(text)
		err := cmd.Run()
		cancel()
		if err == nil {
			ok = append(ok, t[0])
			if t[0] == "xclip" {
				break // xsel would only repeat it
			}
		}
	}
	if len(ok) == 0 && os.Getenv("SSH_TTY") != "" {
		// Over SSH the terminal is the only route; assume OSC 52 landed.
		ok = append(ok, "terminal")
	}
	return ok
}

// osc52 is the escape sequence that asks the terminal to set its clipboard,
// wrapped for tmux and screen when needed.
func osc52(text string) string {
	seq := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
	switch {
	case os.Getenv("TMUX") != "":
		return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
	case strings.HasPrefix(os.Getenv("TERM"), "screen"):
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}

func writeOSC52(text string) {
	var b bytes.Buffer
	b.WriteString(osc52(text))
	_, _ = os.Stdout.Write(b.Bytes())
}
