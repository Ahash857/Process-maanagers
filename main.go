package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// ---------- data ----------

type process struct {
	pid  int
	cpu  string
	mem  string
	name string
}

type (
	procsMsg  []process
	textMsg   struct{ key, text string }
	killedMsg int
	errMsg    error
	tickMsg   time.Time
)

func fetchProcs() tea.Msg {
	out, err := exec.Command("ps", "-eo", "pid,pcpu,pmem,comm", "--sort=-pcpu").Output()
	if err != nil {
		return errMsg(err)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	scanner.Scan() // skip header

	var procs []process
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		procs = append(procs, process{pid, fields[1], fields[2], strings.Join(fields[3:], " ")})
	}
	return procsMsg(procs)
}

// fetchText runs a command and reports its output under the given key.
func fetchText(key, name string, args ...string) tea.Cmd {
	return func() tea.Msg {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil && len(out) == 0 {
			return textMsg{key, err.Error()}
		}
		return textMsg{key, string(out)}
	}
}

func killProc(pid int) tea.Cmd {
	return func() tea.Msg {
		if err := exec.Command("kill", strconv.Itoa(pid)).Run(); err != nil {
			return errMsg(err)
		}
		return killedMsg(pid)
	}
}

func tick() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func refreshAll() tea.Cmd {
	return tea.Batch(
		fetchProcs,
		fetchText("memory", "free", "-h"),
		fetchText("disk", "df", "-h", "-x", "tmpfs", "-x", "devtmpfs"),
	)
}

// ---------- model ----------

// Panels, in focus order (tab cycles through these).
const (
	panelSections = iota
	panelProcs
	panelDetails
	numPanels
)

var panelNames = [numPanels]string{"Sections", "Processes", "Details"}

type model struct {
	width, height int
	focus         int

	sections []string
	secIdx   int

	procs      []process
	procCursor int

	textarea textarea.Model
	typing   bool
	texts    map[string]string // memory / disk output

	confirmPID int
	status     string
}

func (m model) Init() tea.Cmd { return tea.Batch(refreshAll(), tick()) }

// ---------- layout ----------

type layout struct {
	leftW, rightW      int
	secH, procH, bodyH int
	textH, textW       int
	textBoxH           int // textarea rows plus its border
}

func (m model) layout() layout {
	bodyH := max(m.height-1, 3) // last row is the help bar
	leftW := min(max(m.width/3, 30), m.width)
	secH := len(m.sections) + 2
	textH := 2
	textBoxH := textH + 2 // top + bottom border
	return layout{
		leftW:    leftW,
		rightW:   max(m.width-leftW, 0),
		secH:     secH,
		procH:    max(bodyH-secH, textBoxH+3), // box border + textarea + at least 1 list row
		bodyH:    bodyH,
		textH:    textH,
		textW:    max(leftW-4, 1), // processes box border + textarea border
		textBoxH: textBoxH,
	}
}

// visible list rows inside the processes panel (above the textarea)
func (m model) procRows() int {
	l := m.layout()
	return max(l.procH-2-l.textBoxH, 1)
}

// visibleProcs returns the processes matching the textarea filter (all of
// them when the filter is empty). Matches PID or name, case-insensitive.
func (m model) visibleProcs() []process {
	q := strings.ToLower(strings.TrimSpace(m.textarea.Value()))
	if q == "" {
		return m.procs
	}
	var out []process
	for _, p := range m.procs {
		if strings.Contains(strconv.Itoa(p.pid), q) || strings.Contains(strings.ToLower(p.name), q) {
			out = append(out, p)
		}
	}
	return out
}

// ---------- update ----------

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		l := m.layout()
		m.textarea.SetWidth(l.textW)
		m.textarea.SetHeight(l.textH)
	case tickMsg:
		return m, tea.Batch(refreshAll(), tick())
	case procsMsg:
		m.procs = []process(msg)
		m.procCursor = min(m.procCursor, max(len(m.visibleProcs())-1, 0))
	case textMsg:
		if m.texts == nil {
			m.texts = map[string]string{}
		}
		m.texts[msg.key] = msg.text
	case killedMsg:
		m.status = fmt.Sprintf("sent SIGTERM to %d", int(msg))
		return m, fetchProcs
	case errMsg:
		m.status = msg.Error()
	case tea.KeyMsg:
		return m.handleKey(msg)
	default:
		if m.typing {
			var cmd tea.Cmd
			m.textarea, cmd = m.textarea.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if m.typing {
		switch key {
		case "esc": // cancel: clear the filter
			m.textarea.Reset()
			m.textarea.Blur()
			m.typing = false
			m.procCursor = 0
			return m, nil
		case "enter": // apply: keep the filter, go back to the list
			m.textarea.Blur()
			m.typing = false
			return m, nil
		}

		before := m.textarea.Value()
		var cmd tea.Cmd
		m.textarea, cmd = m.textarea.Update(msg)
		if m.textarea.Value() != before {
			m.procCursor = 0
		}
		return m, cmd
	}

	// A popup captures all input while open.
	if m.confirmPID != 0 {
		pid := m.confirmPID
		m.confirmPID = 0
		if key == "y" {
			return m, killProc(pid)
		}
		m.status = "cancelled"
		return m, nil
	}

	// Global keys.
	switch key {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "tab":
		m.focus = (m.focus + 1) % numPanels
		return m, nil
	case "shift+tab":
		m.focus = (m.focus + numPanels - 1) % numPanels
		return m, nil
	case "1", "2", "3":
		m.focus = int(key[0] - '1')
		return m, nil
	}

	// Keys for the focused panel.
	switch m.focus {
	case panelSections:
		switch key {
		case "up", "k":
			m.secIdx = max(m.secIdx-1, 0)
		case "down", "j":
			m.secIdx = min(m.secIdx+1, len(m.sections)-1)
		case "enter", "l", "right":
			if m.sections[m.secIdx] == "processes" {
				m.focus = panelProcs
			}
		}
	case panelProcs:
		procs := m.visibleProcs()
		last := max(len(procs)-1, 0)
		switch key {
		case "up", "k":
			m.procCursor = max(m.procCursor-1, 0)
		case "down", "j":
			m.procCursor = min(m.procCursor+1, last)
		case "pgdown", "ctrl+d":
			m.procCursor = min(m.procCursor+m.procRows(), last)
		case "pgup", "ctrl+u":
			m.procCursor = max(m.procCursor-m.procRows(), 0)
		case "g":
			m.procCursor = 0
		case "G":
			m.procCursor = last
		case "x":
			if len(procs) > 0 {
				m.status = ""
				m.confirmPID = procs[m.procCursor].pid
			}
		case "/":
			m.typing = true
			cmd := m.textarea.Focus()
			return m, cmd
		case "esc", "h", "left":
			m.focus = panelSections
		}
	}
	return m, nil
}

// ---------- rendering helpers ----------

var (
	selected   = lipgloss.NewStyle().Foreground(lipgloss.Color("212")).Bold(true)
	dim        = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	focusColor = lipgloss.Color("42")
	idleColor  = lipgloss.Color("240")
)

// box draws a rounded border of exactly w x h with the title embedded in the
// top edge. content is clipped/padded to fit.
func box(title, content string, w, h int, focused bool) string {
	if w < 4 || h < 3 {
		return ""
	}
	color := idleColor
	if focused {
		color = focusColor
	}
	b := lipgloss.NewStyle().Foreground(color)
	innerW, innerH := w-2, h-2

	label := " " + title + " "
	fill := max(innerW-1-lipgloss.Width(label), 0)
	top := b.Render("╭─") + b.Bold(focused).Render(ansi.Truncate(label, innerW-1, "")) + b.Render(strings.Repeat("─", fill)+"╮")
	// (the "╭─" above consumed 1 of the inner columns)

	lines := strings.Split(content, "\n")
	var sb strings.Builder
	sb.WriteString(top + "\n")
	for i := 0; i < innerH; i++ {
		line := ""
		if i < len(lines) {
			line = ansi.Truncate(lines[i], innerW, "…")
		}
		pad := max(innerW-lipgloss.Width(line), 0)
		sb.WriteString(b.Render("│") + line + strings.Repeat(" ", pad) + b.Render("│") + "\n")
	}
	sb.WriteString(b.Render("╰" + strings.Repeat("─", innerW) + "╯"))
	return sb.String()
}

func (m model) helpBar() string {
	var keys string
	switch m.focus {
	case panelSections:
		keys = "j/k move • enter open"
	case panelProcs:
		keys = "j/k move • pgup/pgdn page • g/G top/bottom • x kill • / type • esc back"
	default:
		keys = ""
	}
	help := "tab/1-3 switch panel • " + keys + " • q quit"
	if m.status != "" {
		help = selected.Render(m.status) + dim.Render("  |  ") + dim.Render(help)
	} else {
		help = dim.Render(help)
	}
	return ansi.Truncate(help, m.width, "…")
}

// ---------- panels ----------

func (m model) sectionsView() string {
	var sb strings.Builder
	for i, s := range m.sections {
		if i == m.secIdx {
			sb.WriteString(selected.Render("> "+s) + "\n")
		} else {
			sb.WriteString("  " + s + "\n")
		}
	}
	return sb.String()
}

func (m model) procsView(rows int) string {
	if len(m.procs) == 0 {
		return "loading..."
	}
	procs := m.visibleProcs()
	if len(procs) == 0 {
		return dim.Render("no matches")
	}
	// window of rows centered on the cursor
	start := min(max(m.procCursor-rows/2, 0), max(len(procs)-rows, 0))
	end := min(start+rows, len(procs))

	var sb strings.Builder
	for i := start; i < end; i++ {
		p := procs[i]
		line := fmt.Sprintf("%6d %5s%% %s", p.pid, p.cpu, p.name)
		if i == m.procCursor {
			sb.WriteString(selected.Render("> "+line) + "\n")
		} else {
			sb.WriteString("  " + line + "\n")
		}
	}
	return sb.String()
}

func (m model) detailsView() string {
	switch sec := m.sections[m.secIdx]; sec {
	case "processes":
		if len(m.procs) == 0 {
			return "loading..."
		}
		procs := m.visibleProcs()
		if len(procs) == 0 {
			return "no matches"
		}
		p := procs[min(m.procCursor, len(procs)-1)]
		cmdline := "(unavailable)"
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p.pid)); err == nil && len(b) > 0 {
			cmdline = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		}
		return fmt.Sprintf("Name:    %s\nPID:     %d\nCPU:     %s%%\nMemory:  %s%%\n\nCommand:\n%s",
			p.name, p.pid, p.cpu, p.mem, cmdline)
	default:
		if t, ok := m.texts[sec]; ok {
			return strings.TrimRight(t, "\n")
		}
		return "loading..."
	}
}

// ---------- view ----------

func (m model) View() string {
	if m.width == 0 {
		return "starting..."
	}
	l := m.layout()

	// processes panel: list (padded to a fixed height) above a bordered textarea
	rows := m.procRows()
	list := strings.TrimRight(m.procsView(rows), "\n")
	list = lipgloss.NewStyle().Height(rows).Render(list)

	borderColor := idleColor
	if m.typing {
		borderColor = focusColor
	}
	input := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(borderColor).
		Render(m.textarea.View())

	procContent := lipgloss.JoinVertical(lipgloss.Left, list, input)

	left := lipgloss.JoinVertical(lipgloss.Left,
		box("1 "+panelNames[panelSections], m.sectionsView(), l.leftW, l.secH, m.focus == panelSections),
		box("2 "+panelNames[panelProcs], procContent, l.leftW, l.procH, m.focus == panelProcs),
	)
	right := box("3 "+panelNames[panelDetails], m.detailsView(), l.rightW, l.bodyH, m.focus == panelDetails)

	body := lipgloss.JoinHorizontal(lipgloss.Top, left, right)

	if m.confirmPID != 0 {
		popup := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("203")).
			Padding(1, 3).
			Render(fmt.Sprintf("Kill PID %d?\n\n(y) yes   (any other key) cancel", m.confirmPID))
		body = lipgloss.Place(m.width, l.bodyH, lipgloss.Center, lipgloss.Center, popup)
	}

	return lipgloss.JoinVertical(lipgloss.Left, body, m.helpBar())
}

func main() {
	ta := textarea.New()
	ta.Placeholder = "Enter process PID or name here"
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	m := model{sections: []string{"processes", "memory", "disk"}, textarea: ta}
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
}
