// dash.go — the live full-screen dashboard: service status, RAM/CPU/device
// stats, network activity. This is the screen you leave open. Keys:
// [s] start/stop the service, [r] refresh, [a] account, [c] chat, [q] quit.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type dashData struct {
	service   string                   // "running" | "stopped" | "?"
	ramUsed   float64                  // GB in use system-wide
	load      [3]float64               // 1/5/15 min
	gpus      []map[string]interface{} // nvidia live stats (nil on Apple Silicon)
	net       map[string]interface{}   // /api/stats
	netErr    bool
	tick      int // local ticks since last cloud fetch
	serveTokS map[int]float64         // live tok/s per serve port (from /metrics)
}

type dashDataMsg dashData
type dashTickMsg struct{}

const dashEvery = 2 * time.Second

// getJSON: the cloud's read endpoints are GET-only (the POST router doesn't
// carry them) — the dashboard stats come from GET /api/stats.
func getJSON(url string) (map[string]interface{}, error) {
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("%s", out["error"])
	}
	return out, nil
}

// servePorts: every port the client should poll for serve stats — the config
// pins plus the default instance port.
func servePorts(c *Config) []int {
	seen := map[int]bool{}
	var out []int
	for _, p := range configPins(c) {
		if p.Port > 0 && !seen[p.Port] {
			seen[p.Port] = true
			out = append(out, p.Port)
		}
	}
	if c.StrataPort > 0 && !seen[c.StrataPort] {
		out = append(out, c.StrataPort)
	}
	return out
}

// promLast: the Prometheus path needs two samples to rate the counter.
var promLast = map[int]struct {
	v float64
	t time.Time
}{}

// pollServeTokS: live tok/s from a serve's /metrics — JSON for the Strata
// serve (live.tok_s, falling back to the batch slots), Prometheus text for
// llama.cpp servers (rate the generation counter between ticks). -1 = no
// answer.
func pollServeTokS(port int) float64 {
	resp, err := (&http.Client{Timeout: 1500 * time.Millisecond}).Get(
		fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	if err != nil {
		delete(promLast, port)
		return -1
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return -1
	}
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") {
		// Prometheus text: delta llamacpp:tokens_predicted_total
		var cur float64
		found := false
		for _, l := range strings.Split(trimmed, "\n") {
			if strings.HasPrefix(l, "llamacpp:tokens_predicted_total ") {
				fmt.Sscanf(l, "llamacpp:tokens_predicted_total %f", &cur)
				found = true
			}
		}
		if !found {
			return -1
		}
		now := time.Now()
		prev, ok := promLast[port]
		promLast[port] = struct {
			v float64
			t time.Time
		}{cur, now}
		if !ok {
			return 0
		}
		dt := now.Sub(prev.t).Seconds()
		if dt < 0.5 || cur < prev.v {
			return 0
		}
		return (cur - prev.v) / dt
	}
	var m map[string]interface{}
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return -1
	}
	live, _ := m["live"].(map[string]interface{})
	if live != nil {
		for _, k := range []string{"tok_s", "tok_s_mean"} {
			if v, ok := live[k].(float64); ok && v > 0 {
				return v
			}
		}
	}
	sum := 0.0
	if slots, ok := m["slots"].([]interface{}); ok {
		for _, s := range slots {
			if sm, ok := s.(map[string]interface{}); ok {
				if v, ok := sm["tok_s"].(float64); ok {
					sum += v
				}
			}
		}
	}
	return sum
}

// dashCollectCmd gathers one snapshot: local stats every tick, cloud stats
// every fifth tick (the DDB scans are heavier than we want at 2 s).
func dashCollectCmd(c *Config) tea.Cmd {
	return func() tea.Msg {
		d := dashData{service: serviceStatus(), ramUsed: ramUsedGB(), load: loadAvg()}
		d.gpus = gpuStats()
		d.serveTokS = map[int]float64{}
		for _, p := range servePorts(c) {
			if v := pollServeTokS(p); v >= 0 {
				d.serveTokS[p] = v
			}
		}
		d.tick = -1 // filled from the model on receipt
		res, err := getJSON(c.Server + "/api/stats")
		if err != nil || res == nil {
			d.netErr = true
		} else {
			d.net = res
		}
		return dashDataMsg(d)
	}
}

func dashTick() tea.Cmd {
	return tea.Tick(dashEvery, func(time.Time) tea.Msg { return dashTickMsg{} })
}

func serviceStatus() string {
	switch runtime.GOOS {
	case "linux":
		if err := systemctlUser("is-active", "ourcompute").Run(); err == nil {
			return "running"
		}
		return "stopped"
	case "darwin":
		out, _ := exec.Command("launchctl", "print", fmt.Sprintf("gui/%d/ai.free.node", os.Getuid())).Output()
		if strings.Contains(string(out), "state = running") {
			return "running"
		}
		return "stopped"
	}
	return "?"
}

func bar(pct float64, w int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	f := int(pct/100*float64(w) + 0.5)
	return strings.Repeat("█", f) + stDim.Render(strings.Repeat("░", w-f))
}

func humanf(v interface{}) string {
	f, ok := v.(float64)
	if !ok {
		return "—"
	}
	switch {
	case f >= 1e6:
		return fmt.Sprintf("%.1fm", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.1fk", f/1e3)
	}
	return strconv.FormatFloat(f, 'f', 0, 64)
}

func (m *setupModel) dashView() string {
	d := &m.dash
	var b strings.Builder
	b.WriteString("\n" + stLogo.Render("  OURCOMPUTE") + stDim.Render("  //  the people's compute network") + "\n\n")

	// identity + live status
	who := m.c.Handle
	if who == "" {
		who = "anonymous"
	}
	node := m.c.NodeID
	if len(node) > 8 {
		node = node[:8]
	}
	status := stWarn.Render("● " + d.service)
	if d.service == "running" {
		status = stOk.Render("● running")
	} else if d.service == "?" {
		status = stDim.Render("● ?")
	}
	live := ""
	if m.running {
		live = "   " + m.spin.View() + " live"
	}
	b.WriteString("  " + stTitle.Render(who) + stDim.Render(" · node "+node) + "   " + status + live + "\n\n")

	// system stats
	ramPct := 0.0
	if m.totalGB > 0 {
		ramPct = d.ramUsed / float64(m.totalGB) * 100
	}
	allocNote := ""
	if m.allocGB > 0 {
		allocNote = stDim.Render(fmt.Sprintf("   (allocated %d)", m.allocGB))
	}
	b.WriteString(fmt.Sprintf("  RAM   %s  %5.1f / %d GB%s\n", bar(ramPct, 22), d.ramUsed, m.totalGB, allocNote))
	cores := runtime.NumCPU()
	cpuPct := d.load[0] / float64(cores) * 100
	b.WriteString(fmt.Sprintf("  CPU   %s  %5.2f / %d cores\n", bar(cpuPct, 22), d.load[0], cores))

	// devices
	b.WriteString("\n  " + stTitle.Render("DEVICES") + "\n")
	portOf := map[int]int{} // device index -> its serve's port (for tok/s)
	for _, sv := range serveGroups(m.c, m.chosen, m.devs, m.allocGB) {
		for _, g := range sv.Gpus {
			portOf[g] = sv.Port
		}
	}
	shown := 0
	for i, dev := range m.devs {
		if !dev.Contributed {
			continue
		}
		shown++
		tok := ""
		if p, ok := portOf[i]; ok {
			if v, ok := d.serveTokS[p]; ok {
				if v > 0 {
					tok = stDim.Render(" · ") + stOk.Render(fmt.Sprintf("%.1f tok/s", v))
				} else {
					tok = stDim.Render(" · 0 tok/s")
				}
			}
		}
		b.WriteString("  " + stCursor.Render(">") + " " + stSel.Render(dev.Name) + stDim.Render(" — "+m.planLine(dev)) + tok + "\n")
		live := false
		for _, g := range d.gpus {
			if g["name"] == dev.Name {
				util, _ := g["util"].(int)
				used, _ := g["used"].(int)
				total, _ := g["total"].(int)
				b.WriteString(fmt.Sprintf("      util %s  %3d%%    mem %d / %d GB\n",
					bar(float64(util), 20), util, used/1024, total/1024))
				live = true
			}
		}
		if !live && strings.Contains(dev.Name, "unified") {
			b.WriteString(fmt.Sprintf("      mem  %s  %5.1f / %d GB\n", bar(ramPct, 20), d.ramUsed, m.totalGB))
		}
	}
	if shown == 0 {
		b.WriteString(stDim.Render("  none contributed") + "\n")
	}

	// network
	b.WriteString("\n  " + stTitle.Render("NETWORK") + "\n")
	if d.net == nil {
		b.WriteString(stDim.Render("  offline — stats unavailable") + "\n")
	} else {
		b.WriteString("  nodes " + stOk.Render(humanf(d.net["nodes_online"])+"/"+humanf(d.net["nodes"])) +
			" online   devices " + humanf(d.net["gpus_active"]) + "/" + humanf(d.net["devices_contributed"]) +
			"   tokens " + humanf(d.net["tokens_total"]) +
			"   tok/s " + humanf(d.net["tok_s_live"]) + "\n")
	}

	sLabel := "start service"
	if d.service == "running" {
		sLabel = "stop service"
	}
	b.WriteString("\n" + stKey.Render("  [s] "+sLabel) + "   " + stKey.Render("[r] refresh") + "   " + stKey.Render("[a] account") + "   " + stKey.Render("[c] chat") + "   " + stKey.Render("[q] quit") + "\n")
	return b.String()
}
