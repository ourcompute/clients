// setup.go — the TUI installer walkthrough: sign in, pick GPUs, allocate RAM,
// review the plan, run setup with live progress, install the service.
// CLI-first experience: `ourcompute setup` is the whole onboarding.

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// ---- styles ----

var (
	stTitle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
	stDim     = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stOk      = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	stWarn    = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	stErr     = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	stSel     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
	stCursor  = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	stKey     = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	stLogo    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
)

const (
	stepWelcome = iota
	stepLogin
	stepGPUs
	stepRAM
	stepPlan
	stepRun
	stepDone
	stepDash
)

type logLineMsg string
type stepDoneMsg struct {
	step string
	err  error
}

// rowMsg: update one status row during the run phase. The default screen is
// the row table — a dashboard of what's loading and what's ready — while raw
// child-process output accumulates in the log buffer behind [l].
type rowMsg struct {
	idx   int
	state string // working | ready | failed
	note  string
}

// runRow: one device group (or the service) in the setup status view.
type runRow struct {
	name  string
	sub   string
	state string // queued | working | ready | failed
	note  string
}

type rowsMsg []runRow

type setupModel struct {
	p        *tea.Program
	step     int
	c        *Config
	devs     []Device
	chosen   []bool
	cursor   int
	totalGB  int
	allocGB  int
	ti       textinput.Model
	pass     bool // current input is a password
	tos      bool // consent gate at the login step (TUI can't read stdin)
	handle   string
	log      []string
	rows     []runRow
	showLogs bool
	spin     spinner.Model
	running  bool
	done     bool
	err      string
	runErr   error
	dash     dashData
}

func newSetupModel(c *Config) *setupModel {
	ti := textinput.New()
	ti.CharLimit = 64
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	return &setupModel{c: c, ti: ti, spin: sp, totalGB: totalRAMGB(), allocGB: totalRAMGB() / 2}
}

func (m *setupModel) Init() tea.Cmd {
	if m.step == stepDash {
		m.running = true // animate the "live" spinner
		return tea.Batch(dashCollectCmd(m.c), func() tea.Msg { return m.spin.Tick() })
	}
	if m.step == stepLogin && m.c.Handle != "" {
		// already signed in — offer to continue or switch
		return nil
	}
	return nil
}

// planLine: what one GPU would run, given the RAM allocation — a config pin
// (the owner's explicit serve for this device) wins over the ladder.
func (m *setupModel) planLine(d Device) string {
	rt, reported, quant := planFor(d.VRAMMB, m.allocGB)
	for _, p := range m.c.StrataServes {
		for _, g := range p.Gpus {
			if g < len(m.devs) && m.devs[g].Name == d.Name {
				rt, reported, quant = "strata", p.Family, p.Quant
			}
		}
	}
	if rt == "" {
		return "below the 8 GB minimum — skipped"
	}
	if rt == "strata" {
		if quant != "" {
			return "strata · " + reported + " (" + quant + ")"
		}
		return "strata · " + reported
	}
	return rt + " · " + modelFor(d.VRAMMB)
}

func (m *setupModel) strataCount() int {
	n := 0
	for i, d := range m.devs {
		if m.chosen[i] && d.Eligible && strings.HasPrefix(m.planLine(d), "strata") {
			n++
		}
	}
	return n
}

func (m *setupModel) View() string {
	var b strings.Builder
	switch m.step {
	case stepWelcome:
		b.WriteString("\n" + stLogo.Render("  OURCOMPUTE") + stDim.Render("  //  the people's compute network") + "\n\n")
		b.WriteString(stDim.Render("  Free AI for all. Forever. No subscriptions.") + "\n\n")
		b.WriteString(stKey.Render("  [enter] begin") + "\n")

	case stepLogin:
		if m.c.Handle != "" {
			b.WriteString("\n  " + stOk.Render("✓") + " signed in as " + stTitle.Render(m.c.Handle) + "\n\n")
			b.WriteString(stKey.Render("  [enter] continue") + "   " + stKey.Render("[c] sign in as someone else") + "\n")
		} else if !m.tos {
			b.WriteString("\n  " + stTitle.Render("Sign in") + "\n\n")
			b.WriteString("  By creating an account you agree to the\n  " + stOk.Render("Terms of Service") + "  (" + siteURL + "/terms)\n  " + stOk.Render("Privacy Policy") + "  (" + siteURL + "/privacy)\n\n")
			b.WriteString(stKey.Render("  [y] I agree") + "   " + stKey.Render("[q] quit") + "\n")
		} else {
			b.WriteString("\n  " + stTitle.Render("Sign in") + stDim.Render("  (no email, no name — handle + passphrase; same form signs you up)") + "\n\n")
			if m.pass {
				b.WriteString("  passphrase " + m.ti.View() + "\n\n")
			} else {
				b.WriteString("  handle     " + m.ti.View() + "\n\n")
			}
			b.WriteString(stKey.Render("  [enter] next") + "\n")
			if m.err != "" {
				if m.err == "signing in…" {
					b.WriteString("\n" + stDim.Render("  " + m.spin.View() + " " + m.err) + "\n")
				} else {
					b.WriteString("\n" + stErr.Render("  " + m.err) + "\n")
				}
			}
		}

	case stepGPUs:
		b.WriteString("\n  " + stTitle.Render("Your hardware") + stDim.Render(fmt.Sprintf("  (%d devices, %d GB system RAM)", len(m.devs), m.totalGB)) + "\n\n")
		for i, d := range m.devs {
			cur := "  "
			box := "[ ]"
			if i == m.cursor {
				cur = stCursor.Render("> ")
			}
			if d.Eligible && m.chosen[i] {
				box = stOk.Render("[x]")
			}
			line := fmt.Sprintf("  %s%s %s — %d MB", cur, box, d.Name, d.VRAMMB)
			if !d.Eligible {
				line = stDim.Render(line)
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n" + stKey.Render("  [space] toggle   [enter] continue") + "\n")

	case stepRAM:
		b.WriteString("\n  " + stTitle.Render("How much system RAM can Strata use?") + "\n")
		b.WriteString(stDim.Render(fmt.Sprintf("  The MoE experts stream through system RAM. Detected: %d GB.", m.totalGB)) + "\n\n")
		b.WriteString("  RAM to allocate " + m.ti.View() + "\n\n")
		b.WriteString(stKey.Render("  [enter] next") + "\n")

	case stepPlan:
		b.WriteString("\n  " + stTitle.Render("The plan") + "\n\n")
		b.WriteString(m.planText() + "\n")
		b.WriteString(stKey.Render("  [enter] run setup") + "   " + stKey.Render("[q] back") + "\n")

	case stepDash:
		return m.dashView()

	case stepRun, stepDone:
		b.WriteString("\n" + stLogo.Render("  OURCOMPUTE") + stDim.Render("  //  the people's compute network") + "\n\n")
		who := m.c.Handle
		if who == "" {
			who = "anonymous"
		}
		node := m.c.NodeID
		if len(node) > 8 {
			node = node[:8]
		}
		live := ""
		if m.running {
			live = "   " + m.spin.View() + " setting up"
		}
		b.WriteString("  " + stTitle.Render(who) + stDim.Render(" · node "+node) + live + "\n")
		b.WriteString(m.runView())
		if m.done && m.runErr == nil {
			b.WriteString("\n" + stOk.Render("  Ready.") + " The service is installed and running.\n\n")
			b.WriteString("    " + stTitle.Render("ourcompute start") + "   " + stTitle.Render("ourcompute stop") + "   " + stTitle.Render("ourcompute status") + "\n\n")
			b.WriteString(stDim.Render("  Free AI for all. Forever. No subscriptions.") + "\n")
		}
		if m.runErr != nil {
			b.WriteString("\n" + stErr.Render("  Stopped: "+m.runErr.Error()) + "\n")
			b.WriteString(stKey.Render("  [q] quit") + "\n")
		}
	}
	return b.String()
}

func (m *setupModel) planText() string {
	var b strings.Builder
	for _, sv := range serveGroups(m.c, m.chosen, m.devs, m.allocGB) {
		var names []string
		for _, g := range sv.Gpus {
			names = append(names, m.devs[g].Name)
		}
		label := strings.Join(names, " + ")
		if len(sv.Gpus) > 1 {
			label = fmt.Sprintf("%d devices together", len(sv.Gpus))
		}
		tag := ""
		if sv.Adopted {
			tag = " — adopted, already running"
		}
		b.WriteString(fmt.Sprintf("  %s → Strata %s (%s, %d GB RAM)%s\n",
			label, sv.Family, sv.Quant, sv.BudgetGB, tag))
	}
	for i, d := range m.devs {
		if !m.chosen[i] || !d.Eligible {
			continue
		}
		if rt, _, _ := planFor(d.VRAMMB, m.allocGB); rt == "ollama" && !pinnedDevice(m.c, i) {
			b.WriteString("  " + d.Name + " → " + m.planLine(d) + "\n")
		}
	}
	if need, have := diskShortfall(m.c, m.chosen, m.devs, m.allocGB); need > 0 && have >= 0 && need > have {
		b.WriteString("\n  " + stErr.Render(fmt.Sprintf("not enough disk: ~%d GB of downloads left, %d GB free", need, have)) + "\n")
		b.WriteString(stDim.Render("  clean up space before continuing") + "\n")
	}
	return b.String()
}

// pinnedDevice: does a config pin cover this device index?
func pinnedDevice(c *Config, i int) bool {
	for _, p := range configPins(c) {
		for _, g := range p.Gpus {
			if g == i {
				return true
			}
		}
	}
	return false
}

func (m *setupModel) runView() string {
	var b strings.Builder
	b.WriteString("\n  " + stTitle.Render("DEVICES") + "\n")
	for _, r := range m.rows {
		if r.name == "service" {
			continue
		}
		b.WriteString("  " + stCursor.Render(">") + " " + stTitle.Render(r.name) + stDim.Render(" — "+r.sub) + "\n")
		b.WriteString("      " + m.rowState(r) + "\n")
	}
	for _, r := range m.rows {
		if r.name != "service" {
			continue
		}
		b.WriteString("\n  " + stTitle.Render("SERVICE") + "\n      " + m.rowState(r) + "\n")
	}
	if m.showLogs {
		b.WriteString("\n" + stDim.Render("  LOG  (newest last)") + "\n")
		tail := m.log
		if len(tail) > 18 {
			tail = tail[len(tail)-18:]
		}
		for _, l := range tail {
			b.WriteString(stDim.Render("    "+strings.TrimSpace(l)) + "\n")
		}
	}
	footer := "\n" + stKey.Render("  [l] logs") + stDim.Render(fmt.Sprintf(" (%d)", len(m.log)))
	if !m.running {
		footer += "   " + stKey.Render("[q] quit")
	}
	b.WriteString(footer + "\n")
	return b.String()
}

// rowState: the status glyph for one setup row.
func (m *setupModel) rowState(r runRow) string {
	switch r.state {
	case "ready":
		return stOk.Render("✓ ready")
	case "failed":
		return stErr.Render("✗ failed") + stDim.Render(" "+r.note)
	case "working":
		if r.note != "" {
			return m.spin.View() + " " + r.note
		}
		return m.spin.View() + " working"
	}
	return stDim.Render("○ queued")
}

// buildRows: the status table for the run phase — one row per strata serve
// group (non-adopted; adopted instances are already running) plus the service.
func (m *setupModel) buildRows() []runRow {
	var rows []runRow
	for _, sv := range serveGroups(m.c, m.chosen, m.devs, m.allocGB) {
		if sv.Adopted {
			continue
		}
		name := fmt.Sprintf("GPU %v", sv.Gpus)
		if len(sv.Gpus) == 1 {
			name = m.devs[sv.Gpus[0]].Name
		}
		rows = append(rows, runRow{name: name, sub: "strata · " + sv.Quant, state: "queued"})
	}
	for i, d := range m.devs {
		if !m.chosen[i] || !d.Eligible {
			continue
		}
		if rt, _, _ := planFor(d.VRAMMB, m.allocGB); rt == "ollama" {
			rows = append(rows, runRow{name: d.Name, sub: m.planLine(d), state: "queued"})
		}
	}
	rows = append(rows, runRow{name: "service", sub: "ourcompute-node", state: "queued"})
	return rows
}

// groupRow: the status-row index for a serve group (matches buildRows order).
func (m *setupModel) groupRow(sv strataServe) int {
	idx := 0
	for _, s := range serveGroups(m.c, m.chosen, m.devs, m.allocGB) {
		if s.Adopted {
			continue
		}
		if s.Quant == sv.Quant && fmt.Sprint(s.Gpus) == fmt.Sprint(sv.Gpus) {
			return idx
		}
		idx++
	}
	return -1
}

// setRow: queue a status-row update from the run goroutine.
func (m *setupModel) setRow(idx int, state, note string) {
	if idx >= 0 && m.p != nil {
		m.p.Send(rowMsg{idx: idx, state: state, note: note})
	}
}

// percentOf: the progress percent in a line like "pulling abc: 45% ▕██▏", -1 if none.
func percentOf(line string) int {
	i := strings.Index(line, "%")
	if i <= 0 {
		return -1
	}
	j := i
	for j > 0 && line[j-1] >= '0' && line[j-1] <= '9' {
		j--
	}
	if j == i {
		return -1
	}
	var p int
	fmt.Sscanf(line[j:i], "%d", &p)
	return p
}

func (m *setupModel) logf(format string, a ...interface{}) {
	m.log = append(m.log, fmt.Sprintf(format, a...))
}

func (m *setupModel) runStep(name string, fn func() error) tea.Cmd {
	return func() tea.Msg {
		if m.p != nil {
			m.p.Send(logLineMsg("RUN " + name))
		}
		err := fn()
		return stepDoneMsg{step: name, err: err}
	}
}

func (m *setupModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		if m.running {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			return m, cmd
		}
		return m, nil
	case logLineMsg:
		m.log = append(m.log, string(msg))
		if len(m.log) > 500 {
			m.log = m.log[len(m.log)-500:]
		}
		return m, nil
	case rowMsg:
		if msg.idx >= 0 && msg.idx < len(m.rows) {
			m.rows[msg.idx].state = msg.state
			m.rows[msg.idx].note = msg.note
		}
		return m, nil
	case rowsMsg:
		m.rows = msg
		return m, nil
	case stepDoneMsg:
		m.running = false
		if msg.err != nil {
			m.runErr = msg.err
			m.err = msg.err.Error()
			m.logf("WARN %s: %v", msg.step, msg.err)
			return m, nil
		}
		m.err = ""
		m.logf("OK %s", msg.step)
		if m.step == stepRun {
			m.step = stepDash
			m.done = true
			return m, m.enterDash()
		}
		return m, m.advance()
	case dashTickMsg:
		return m, dashCollectCmd(m.c)
	case dashDataMsg:
		m.dash = dashData(msg)
		return m, dashTick()
	case tea.KeyMsg:
		if os.Getenv("OURCOMPUTE_DEBUG") != "" {
			f, _ := os.OpenFile("/tmp/opencode/tui-keys.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if f != nil {
				f.WriteString(msg.String() + "\n")
				f.Close()
			}
		}
		// text-input steps: every key types except enter/ctrl+c, which act
		if (m.step == stepLogin && m.tos && (m.c.Handle == "" || m.pass)) || m.step == stepRAM {
			if ks := msg.String(); ks != "enter" && ks != "ctrl+c" {
				var cmd tea.Cmd
				m.ti, cmd = m.ti.Update(msg)
				return m, cmd
			}
		}
		switch msg.String() {
		case "ctrl+c", "q":
			if m.step == stepRun && m.running {
				return m, nil
			}
			if m.step == stepPlan {
				m.step = stepGPUs
				return m, nil
			}
			if m.step == stepDash {
				// quitting the dashboard takes the whole node down with it
				serviceCtl("stop")
				stopServes()
			}
			return m, tea.Quit
		case "enter":
			return m, m.enter()
		case "y":
			if m.step == stepLogin && m.c.Handle == "" && !m.tos {
				m.tos = true // consent accepted
				return m, nil
			}
		case " ", "space":
			if m.step == stepGPUs && m.devs[m.cursor].Eligible {
				m.chosen[m.cursor] = !m.chosen[m.cursor]
			}
			return m, nil
		case "up", "k":
			if m.step == stepGPUs && m.cursor > 0 {
				m.cursor--
			}
			return m, nil
		case "down", "j":
			if m.step == stepGPUs && m.cursor < len(m.devs)-1 {
				m.cursor++
			}
			return m, nil
		case "c":
			if m.step == stepLogin && m.c.Handle != "" {
				m.c.Token, m.c.Handle = "", ""
				m.ti.SetValue("")
				m.ti.Focus()
				return m, nil
			}
			if m.step == stepDash {
				openBrowser(siteURL + "/chat/")
				return m, nil
			}
		case "l":
			if m.step == stepRun {
				m.showLogs = !m.showLogs
				return m, nil
			}
		case "s":
			if m.step == stepDash {
				act := "start"
				if m.dash.service == "running" {
					act = "stop"
				}
				serviceCtl(act)
				if act == "stop" {
					stopServes()
				} else {
					startServes(m.c)
				}
				return m, dashCollectCmd(m.c)
			}
		case "r":
			if m.step == stepDash {
				return m, dashCollectCmd(m.c)
			}
		case "a":
			if m.step == stepDash {
				openBrowser(siteURL + "/account/")
				return m, nil
			}
		}
	}
	return m, nil
}

func (m *setupModel) enter() tea.Cmd {
	switch m.step {
	case stepWelcome:
		m.step = stepLogin
		if m.c.Handle == "" {
			m.ti.Prompt = ""
			m.ti.Placeholder = "handle"
			m.ti.SetValue("")
			m.pass = false
			m.ti.Focus()
		}
	case stepLogin:
		if m.c.Handle == "" && !m.tos {
			return nil // [y] on the consent screen gates the step
		}
		if m.c.Handle == "" {
			if !m.pass {
				m.handle = m.ti.Value()
				m.ti.SetValue("")
				m.ti.Placeholder = "passphrase"
				m.ti.EchoMode = textinput.EchoPassword
				m.pass = true
				return nil
			}
			if m.handle == "" || m.ti.Value() == "" {
				return nil
			}
			m.err = "signing in…"
			return m.runStep("sign in as "+m.handle, func() error {
				return loginDo(m.c, m.handle, m.ti.Value(), m.tos)
			})
		}
		return m.advance()
	case stepGPUs:
		return m.advance()
	case stepRAM:
		if m.ti.Value() != "" {
			fmt.Sscanf(m.ti.Value(), "%d", &m.allocGB)
		}
		return m.advance()
	case stepPlan:
		if need, have := diskShortfall(m.c, m.chosen, m.devs, m.allocGB); need > 0 && have >= 0 && need > have {
			return nil // the warning is on the screen — make them clean up first
		}
		// switch to the live view now — runAll streams through it
		m.step = stepRun
		m.running = true
		return tea.Batch(m.runStep("setup", m.runAll), m.spin.Tick)
	}
	return nil
}

// advance: move to the next interactive step, skipping ones that don't apply.
// enterDash: land on the live dashboard — refresh device list from the live
// config so the contributed rows match what the service is actually running.
func (m *setupModel) enterDash() tea.Cmd {
	m.running = true
	if m.c.AllocGB > 0 {
		m.allocGB = m.c.AllocGB
	}
	m.devs = detectGPUs()
	set := map[string]bool{}
	for _, n := range m.c.Contributed {
		set[n] = true
	}
	for i := range m.devs {
		if set[m.devs[i].Name] {
			m.devs[i].Contributed = true
		}
	}
	return tea.Batch(dashCollectCmd(m.c), func() tea.Msg { return m.spin.Tick() })
}

func (m *setupModel) advance() tea.Cmd {
	switch m.step {
	case stepLogin:
		m.step = stepGPUs
		m.devs = detectGPUs()
		m.chosen = make([]bool, len(m.devs))
		for i, d := range m.devs {
			m.chosen[i] = d.Eligible
		}
		if len(m.devs) == 0 {
			m.logf("WARN no devices detected")
		}
	case stepGPUs:
		if m.strataCount() > 0 {
			m.step = stepRAM
			m.allocGB = m.totalGB / 2 // default: half of what the machine has
			m.ti.SetValue("")
			m.ti.Placeholder = fmt.Sprintf("%d (default)", m.allocGB)
			m.ti.EchoMode = textinput.EchoNormal
			m.ti.Focus()
		} else {
			m.allocGB = m.totalGB / 2
			m.step = stepPlan
		}
	case stepRAM:
		if m.allocGB == 0 {
			m.allocGB = m.totalGB / 2
		}
		m.step = stepPlan
	}
	return nil
}

// runAll: the whole execution phase. Status rows drive the default screen;
// raw child-process output streams to the log buffer behind [l].
func (m *setupModel) runAll() error {
	send := func(s string) {
		if m.p != nil {
			m.p.Send(logLineMsg(s))
		}
	}
	// 1. save the plan into config
	var chosen []string
	for i, d := range m.devs {
		if m.chosen[i] && d.Eligible {
			chosen = append(chosen, d.Name)
		}
	}
	m.c.Contributed = chosen
	m.c.AllocGB = m.allocGB
	if m.c.NodeID == "" {
		m.c.NodeID = newNodeID()
	}
	saveConfig(m.c)
	send("plan saved: " + strings.Join(chosen, ", "))

	rows := m.buildRows()
	if m.p != nil {
		m.p.Send(rowsMsg(rows))
	}
	svcIdx := -1
	ollamaIdx := map[string]int{}
	for i, r := range rows {
		switch {
		case r.name == "service":
			svcIdx = i
		case strings.HasPrefix(r.sub, "strata"):
			// group rows are addressed by m.groupRow() during the run
		default:
			ollamaIdx[r.name] = i
		}
	}

	// 2. strata setup, one serve per group (the long one). The setup script
	// starts the serve and stays resident, so once it says ready we move on
	// and let it keep running in the background. Adopted groups (an instance
	// already running on its own port) are skipped — the client just forwards.
	if m.strataCount() > 0 {
		dir := strataDir()
		if dir == "" {
			return fmt.Errorf("no bundled strata tree (run this from the installed package)")
		}
		for _, sv := range serveGroups(m.c, m.chosen, m.devs, m.allocGB) {
			if sv.Adopted {
				continue
			}
			idx := m.groupRow(sv)
			args := append([]string{"--yes"}, setupArgs(sv.Quant)...)
			var gpus []string
			for _, g := range sv.Gpus {
				gpus = append(gpus, fmt.Sprint(g))
			}
			if len(gpus) == 1 {
				args = append(args, "--gpu", gpus[0])
			} else if len(gpus) > 1 {
				args = append(args, "--gpus", strings.Join(gpus, ","))
			}
			if sv.Port > 0 && sv.Port != strataPortDefault {
				args = append(args, "--port", strconv.Itoa(sv.Port))
			}
			if sv.BudgetGB > 0 && sv.BudgetGB < m.totalGB {
				args = append(args, "--resident-budget-gib", strconv.Itoa(sv.BudgetGB))
			}
			m.setRow(idx, "working", "preparing")
			send("strata setup (" + sv.Quant + ") — venv, deps, model")
			pidfile := filepath.Join(configDir(), fmt.Sprintf("serve-%d.pid", sv.Port))
			if err := streamCmdUntilPid(setupScript(dir), dir, pidfile, args, send, func(line string) bool {
				l := strings.ToLower(line)
				switch {
				case strings.Contains(l, "ready:"):
					m.setRow(idx, "ready", "serving")
					return true
				case strings.Contains(l, "loading the experts"):
					m.setRow(idx, "working", "loading model into RAM")
				case strings.Contains(l, "experts loaded"):
					m.setRow(idx, "working", "filling GPU cache")
				case percentOf(l) >= 0:
					m.setRow(idx, "working", fmt.Sprintf("downloading %d%%", percentOf(l)))
				}
				return false
			}); err != nil {
				m.setRow(idx, "failed", err.Error())
				return fmt.Errorf("strata setup: %w", err)
			}
		}
	}

	// 3. ollama pulls
	if ollamaReady() {
		for i, d := range m.devs {
			if !m.chosen[i] || !d.Eligible {
				continue
			}
			rt, _, _ := planFor(d.VRAMMB, m.allocGB)
			if rt != "ollama" {
				continue
			}
			model := modelFor(d.VRAMMB)
			idx := ollamaIdx[d.Name]
			m.setRow(idx, "working", "downloading")
			send("ollama pull " + model)
			if err := streamCmd("ollama", "", []string{"pull", model}, func(line string) {
				send(line)
				if p := percentOf(line); p >= 0 {
					m.setRow(idx, "working", fmt.Sprintf("downloading %d%%", p))
				}
			}); err != nil {
				m.setRow(idx, "failed", err.Error())
				send("ollama pull " + model + ": " + err.Error())
			} else {
				m.setRow(idx, "ready", "")
			}
		}
	} else if hasOllama(m) {
		send("ollama not running — its devices can't answer until it starts")
	}

	// 4. the service — if it's already running, setup just rewrote the config
	// (maybe the token), so restart it so the live process picks that up.
	m.setRow(svcIdx, "working", "installing")
	send("installing the service")
	wasActive := serviceActive()
	if err := installService(); err != nil {
		m.setRow(svcIdx, "failed", err.Error())
		send(err.Error())
	} else if wasActive {
		if err := serviceCtl("restart"); err != nil {
			m.setRow(svcIdx, "failed", err.Error())
			send("service restart: " + err.Error())
		} else {
			m.setRow(svcIdx, "ready", "restarted")
		}
	} else {
		m.setRow(svcIdx, "ready", "running")
	}
	return nil
}

func hasOllama(m *setupModel) bool {
	for i, d := range m.devs {
		if m.chosen[i] && d.Eligible {
			rt, _, _ := planFor(d.VRAMMB, m.allocGB)
			if rt == "ollama" {
				return true
			}
		}
	}
	return false
}

// streamCmd runs a command with stdout/stderr piped, sending each line through
// send, and waits.
func streamCmd(name, dir string, args []string, send func(string)) error {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			send("  " + line)
		}
	}
	return cmd.Wait()
}

// streamCmdUntil: like streamCmd, but the command is detached (new session)
// and the call returns as soon as until() flags a line as the completion
// marker — the process keeps running in the background (a serve setup
// started for us). The pipe keeps draining so the child never blocks.
func streamCmdUntil(name, dir string, args []string, send func(string), until func(string) bool) error {
	return streamCmdUntilPid(name, dir, "", args, send, until)
}

// streamCmdUntilPid: as streamCmdUntil, and while the child stays resident
// (the setup's "ready:" path), its PID lives in pidfile so `ourcompute stop` can
// take the serve down with the service.
func streamCmdUntilPid(name, dir, pidfile string, args []string, send func(string), until func(string) bool) error {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if pidfile != "" {
		os.WriteFile(pidfile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		send("  " + line)
		if until != nil && until(line) {
			go func() {
				for sc.Scan() {
					if l := strings.TrimSpace(sc.Text()); l != "" {
						send("  " + l)
					}
				}
			}()
			return nil
		}
	}
	return cmd.Wait()
}

// installService: the button, but as a service. systemd user unit on linux,
// LaunchAgent on darwin, scheduled task on windows.
func installService() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("systemctl"); err != nil {
			return fmt.Errorf("no systemd — start it with: ourcompute run")
		}
		if os.Getenv("XDG_RUNTIME_DIR") == "" {
			if _, err := os.Stat(fmt.Sprintf("/run/user/%d/bus", os.Getuid())); err != nil {
				return fmt.Errorf("no systemd user session — start it with: ourcompute run")
			}
		}
		dir := filepath.Join(configDir(), "..", ".config", "systemd", "user")
		if h := os.Getenv("OURCOMPUTE_HOME"); h == "" {
			home, _ := os.UserHomeDir()
			dir = filepath.Join(home, ".config", "systemd", "user")
		}
		os.MkdirAll(dir, 0o755)
		unit := "[Unit]\nDescription=OURCOMPUTE node — the people's compute network\n[Service]\nExecStart=" + exe + " run\nRestart=on-failure\nRestartSec=10\n[Install]\nWantedBy=default.target\n"
		if err := os.WriteFile(filepath.Join(dir, "ourcompute.service"), []byte(unit), 0o644); err != nil {
			return err
		}
		systemctlUser("daemon-reload").Run()
		return systemctlUser("enable", "--now", "ourcompute").Run()
	case "darwin":
		home, _ := os.UserHomeDir()
		dir := filepath.Join(home, "Library", "LaunchAgents")
		os.MkdirAll(dir, 0o755)
		plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>ai.free.node</string>
  <key>ProgramArguments</key><array><string>` + exe + `</string><string>run</string></array>
  <key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
</dict></plist>`
		if err := os.WriteFile(filepath.Join(dir, "ai.free.node.plist"), []byte(plist), 0o644); err != nil {
			return err
		}
		if err := exec.Command("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), filepath.Join(dir, "ai.free.node.plist")).Run(); err != nil {
			return exec.Command("launchctl", "load", filepath.Join(dir, "ai.free.node.plist")).Run()
		}
		return nil
	case "windows":
		return exec.Command("schtasks", "/create", "/tn", "OURCOMPUTE", "/tr", "\""+exe+"\" run", "/sc", "onlogon", "/f").Run()
	}
	return fmt.Errorf("no service mechanism for %s — start it with: ourcompute run", runtime.GOOS)
}

// serviceActive: is the ourcompute service already running? setup restarts it so
// a re-login's new token (or any config change) takes effect immediately.
func serviceActive() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	out, err := systemctlUser("is-active", "ourcompute").Output()
	return err == nil && strings.TrimSpace(string(out)) == "active"
}

// serviceCtl: ourcompute start / stop.
// systemctlUser runs systemctl --user, falling back to the default runtime dir
// when the session never got one (ssh sessions that predate lingering).
func systemctlUser(args ...string) *exec.Cmd {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(os.Environ(), fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	return cmd
}

func serviceCtl(action string) error {
	switch runtime.GOOS {
	case "linux":
		return systemctlUser(action, "ourcompute").Run()
	case "darwin":
		target := fmt.Sprintf("gui/%d/ai.free.node", os.Getuid())
		if action == "start" {
			return exec.Command("launchctl", "kickstart", target).Run()
		}
		return exec.Command("launchctl", "bootout", target).Run()
	case "windows":
		if action == "start" {
			return exec.Command("schtasks", "/run", "/tn", "OURCOMPUTE").Run()
		}
		return exec.Command("schtasks", "/end", "/tn", "OURCOMPUTE").Run()
	}
	return fmt.Errorf("no service on %s — use: ourcompute run", runtime.GOOS)
}

// loginDo: sign in or sign up (same form), save the token. tosAgreed is the
// consent gate — the TUI passes true (it showed the prompt); the CLI prompts
// here, but only when the path actually creates an account.
func loginDo(c *Config, handle, pass string, tosAgreed bool) error {
	out, err := post(c, "/api/login", map[string]interface{}{"handle": handle, "passphrase": pass})
	if err != nil {
		if !tosAgreed {
			fmt.Printf("This creates a new account. I agree to the Terms of Service and Privacy Policy\n  %s/terms · %s/privacy\n[y/N] ", siteURL, siteURL)
			var ans string
			fmt.Scanln(&ans)
			if !strings.HasPrefix(strings.ToLower(ans), "y") {
				return fmt.Errorf("not agreed — not signing up")
			}
		}
		ch, n, perr := powSolve(c)
		if perr != nil {
			return perr
		}
		out, err = post(c, "/api/signup", map[string]interface{}{"handle": handle, "passphrase": pass,
			"challenge": ch, "nonce": n, "tos_agreed": true})
		if err != nil {
			if strings.Contains(err.Error(), "already taken") {
				// handle exists — the login failure was a wrong passphrase
				return fmt.Errorf("no such handle or wrong passphrase")
			}
			return err
		}
	}
	c.Token, c.Handle = out["token"].(string), handle
	if c.NodeID == "" {
		c.NodeID = newNodeID()
	}
	saveConfig(c)
	return nil
}

func runSetupTUI(c *Config) {
	runTUI(newSetupModel(c))
}

// runDashboard: `ourcompute dashboard` — straight to the live view for an
// already-configured node.
func runDashboard(c *Config) {
	if c.Token == "" || c.NodeID == "" {
		fmt.Println("not set up yet — running setup first")
		runSetupTUI(c)
		return
	}
	m := newSetupModel(c)
	if c.AllocGB > 0 {
		m.allocGB = c.AllocGB
	}
	m.step = stepDash
	runTUI(m)
}

func runTUI(m *setupModel) {
	opts := []tea.ProgramOption{tea.WithAltScreen()}
	// curl | sh hands us a pipe on stdin — grab the controlling terminal so
	// the walkthrough still gets keystrokes.
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		if tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
			defer tty.Close()
			opts = append(opts, tea.WithInput(tty), tea.WithOutput(os.Stdout))
		}
	}
	p := tea.NewProgram(m, opts...)
	m.p = p
	if _, err := p.Run(); err != nil {
		fmt.Println("tui failed:", err)
		return
	}
}
