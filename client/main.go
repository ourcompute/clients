// ourcompute-node — OURCOMPUTE fleet client.
// Detects GPUs, lets you contribute them, pulls the right Qwen model via
// Ollama, and heartbeats to the Coalition backend. Stdlib only.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const version = "0.1.0"
const defaultServer = "https://ourcompute.org"

// siteURL: the public site — the dashboard's [a] key opens the account page
// here. 
const siteURL = "https://ourcompute.org"

type Device struct {
	Name       string `json:"name"`
	VRAMMB     int    `json:"vram_mb"`
	Eligible   bool   `json:"eligible"`
	Contributed bool  `json:"contributed"`
	Runtime    string `json:"runtime"`
	Quant      string `json:"quant,omitempty"`
	Model      string `json:"model"`
	Fprint     string `json:"fprint,omitempty"`
}

type Config struct {
	Server      string   `json:"server"`
	Token       string   `json:"token"`
	Handle      string   `json:"handle"`
	NodeID      string   `json:"node_id"`
	Contributed []string `json:"contributed"`
	Peers       int      `json:"peers"`
	Tip         string   `json:"tip"`
	AllocGB      int           `json:"alloc_gb,omitempty"`
	StrataPort   int           `json:"strata_port,omitempty"`
	StrataServes []strataServe `json:"strata_serves,omitempty"` // explicit per-group serves (pins)
	RouterMaddr  string        `json:"router_maddr,omitempty"`
	On           bool          `json:"on,omitempty"`
}

const minVRAMMB = 8000

// modelFor picks the Qwen3 tier that fits the VRAM.
// Boundaries sit just under nominal card sizes (a 16 GB card reports ~16376 MB).
func modelFor(vramMB int) string {
	switch {
	case vramMB < 8000:
		return ""
	case vramMB < 12000:
		return "qwen3:4b"
	case vramMB < 16000:
		return "qwen3:8b"
	case vramMB < 24000:
		return "qwen3:14b"
	case vramMB < 32000:
		return "qwen3:30b-a3b"
	default:
		return "qwen3:32b"
	}
}

func configDir() string {
	if h := os.Getenv("OURCOMPUTE_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".ourcompute")
	// one-time migration from the old ~/.freeai home
	if old := filepath.Join(home, ".freeai"); dir != old {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			if _, err := os.Stat(old); err == nil {
				_ = os.Rename(old, dir)
			}
		}
	}
	return dir
}

func loadConfig() *Config {
	c := &Config{Server: defaultServer}
	b, err := os.ReadFile(filepath.Join(configDir(), "config.json"))
	if err == nil {
		json.Unmarshal(b, c)
	}
	if c.Server == "" {
		c.Server = defaultServer
	}
	return c
}

func saveConfig(c *Config) {
	os.MkdirAll(configDir(), 0o700)
	b, _ := json.MarshalIndent(c, "", "  ")
	os.WriteFile(filepath.Join(configDir(), "config.json"), b, 0o600)
}

func newNodeID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// detectGPUs returns detected devices (not yet filtered by eligibility).
func detectGPUs() []Device {
	var out []Device
	// NVIDIA via nvidia-smi (Linux + Windows)
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		o, err := exec.Command(p, "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output()
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(o)), "\n") {
				if line == "" {
					continue
				}
				parts := strings.SplitN(line, ",", 2)
				if len(parts) != 2 {
					continue
				}
				var mb int
				fmt.Sscanf(strings.TrimSpace(parts[1]), "%d", &mb)
				out = append(out, Device{Name: strings.TrimSpace(parts[0]), VRAMMB: mb})
			}
		}
	}
	// Apple Silicon: unified memory counts as VRAM
	if len(out) == 0 && runtime.GOOS == "darwin" {
		o, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err == nil {
			var bytes int
			fmt.Sscanf(strings.TrimSpace(string(o)), "%d", &bytes)
			if bytes > 0 {
				out = append(out, Device{Name: "Apple Silicon (unified)", VRAMMB: bytes / 1024 / 1024})
			}
		}
	}
	// AMD via rocm-smi (best effort)
	if len(out) == 0 {
		if p, err := exec.LookPath("rocm-smi"); err == nil {
			o, err := exec.Command(p, "--showmeminfo", "vram", "--json").Output()
			if err == nil {
				var m map[string]map[string]interface{}
				if json.Unmarshal(o, &m) == nil {
					for card, v := range m {
						var mb float64
						if x, ok := v["VRAM Total Memory (B)"].(float64); ok {
							mb = x / 1024 / 1024
						}
						if mb > 0 {
							out = append(out, Device{Name: "AMD " + card, VRAMMB: int(mb)})
						}
					}
				}
			}
		}
	}
	// de-dupe names (two identical cards must not collide in the backend)
	seen := map[string]int{}
	for i := range out {
		seen[out[i].Name]++
		if n := seen[out[i].Name]; n > 1 {
			out[i].Name = fmt.Sprintf("%s #%d", out[i].Name, n)
		}
	}
	for i := range out {
		out[i].Eligible = out[i].VRAMMB >= minVRAMMB
		out[i].Runtime, out[i].Model, out[i].Quant = planFor(out[i].VRAMMB, totalRAMGB())
	}
	return out
}

func ollamaReady() bool {
	p, err := exec.LookPath("ollama")
	if err != nil {
		return false
	}
	return exec.Command(p, "list").Run() == nil
}

// warmOllama: keep contributed ollama models resident in VRAM. Ollama evicts
// idle models after ~5 min; a load-only generate every 4 minutes keeps them
// pinned, so the first request after idle answers at speed instead of paying
// a cold model load. Runs once at startup, then on the tick.
func warmOllama(c *Config) {
	for {
		if ollamaReady() {
			for _, d := range detectGPUs() {
				if !d.Eligible || !contributed(c, d.Name) || d.Model == "" || d.Runtime == "strata" {
					continue
				}
				ollamaAPI("/api/generate", map[string]interface{}{
					"model": d.Model, "keep_alive": "30m", "stream": false,
				}, 2*time.Minute)
			}
		}
		time.Sleep(4 * time.Minute)
	}
}

// ollamaGenerate runs one inference job through the local Ollama API.
// The client's command surface is closed: pull + generate. Nothing else.
func ollamaGenerate(model, prompt string) (int, float64, string, string, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"model": model, "prompt": prompt, "stream": false, "keep_alive": "10m",
	})
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post(
		"http://127.0.0.1:11434/api/generate", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, 0, "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Response      string  `json:"response"`
		Thinking      string  `json:"thinking"`
		EvalCount     int     `json:"eval_count"`
		EvalDurationN float64 `json:"eval_duration_ns"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, 0, "", "", err
	}
	tokS := 0.0
	if out.EvalDurationN > 0 {
		tokS = float64(out.EvalCount) / (out.EvalDurationN / 1e9)
	}
	return out.EvalCount, tokS, out.Response, out.Thinking, nil
}

// gpuStats returns live utilization per GPU (nvidia only for now).
func gpuStats() []map[string]interface{} {
	p, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil
	}
	o, err := exec.Command(p, "--query-gpu=name,utilization.gpu,memory.used,memory.total",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	var out []map[string]interface{}
	for _, line := range strings.Split(strings.TrimSpace(string(o)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) != 4 {
			continue
		}
		var util, used, total int
		fmt.Sscanf(strings.TrimSpace(parts[1]), "%d", &util)
		fmt.Sscanf(strings.TrimSpace(parts[2]), "%d", &used)
		fmt.Sscanf(strings.TrimSpace(parts[3]), "%d", &total)
		out = append(out, map[string]interface{}{
			"name": strings.TrimSpace(parts[0]), "util": util, "used": used, "total": total,
		})
	}
	return out
}

func ollamaPull(model string) error {
	p, err := exec.LookPath("ollama")
	if err != nil {
		return fmt.Errorf("ollama not installed")
	}
	fmt.Printf("pulling %s ...\n", model)
	cmd := exec.Command(p, "pull", model)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func post(c *Config, path string, body map[string]interface{}) (map[string]interface{}, error) {
	if c.Token != "" {
		body["token"] = c.Token
	}
	b, _ := json.Marshal(body)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Post(c.Server+path, "application/json", bytes.NewReader(b))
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

func powSolve(c *Config) (string, int, error) {
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Get(c.Server + "/api/pow")
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	var j struct {
		Challenge string `json:"challenge"`
		Prefix    string `json:"prefix"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil || j.Challenge == "" {
		return "", 0, fmt.Errorf("no challenge")
	}
	for n := 0; n < 50000000; n++ {
		h := sha256.Sum256([]byte(j.Challenge + strconv.Itoa(n)))
		if strings.HasPrefix(hex.EncodeToString(h[:]), j.Prefix) {
			return j.Challenge, n, nil
		}
	}
	return "", 0, fmt.Errorf("no solution")
}

func devicesPayload(c *Config, devs []Device) []interface{} {
	set := map[string]bool{}
	for _, n := range c.Contributed {
		set[n] = true
	}
	var out []interface{}
	for i, d := range devs {
		d.Contributed = set[d.Name] || d.Contributed
		// report the plan so the cloud routes the right sizes to this machine
		// (a pinned device reports its pin's family — that serve answers for it)
		if sv := serveForDevice(c, i, devs, c.AllocGB); sv.Family != "" {
			d.Runtime, d.Model, d.Quant = "strata", sv.Family, sv.Quant
		} else if rt, reported, quant := planFor(d.VRAMMB, c.AllocGB); rt != "" {
			d.Runtime, d.Model, d.Quant = rt, reported, quant
		}
		d.Fprint = modelFingerprint(d.Quant)  // pinned-model check; empty if not found
		out = append(out, d)
	}
	return out
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func usage() {
	fmt.Println(`ourcompute — the people's compute network
usage:
  ourcompute setup                             walk me through install + setup (the TUI)
  ourcompute start / stop                      the service — the button, but as a command
  ourcompute dashboard                         live full-screen view — [s] stop/start, [q] quit
  ourcompute gui                               dashboard in your browser
  ourcompute detect                            list detected devices
  ourcompute login <handle> <passphrase>       sign in or sign up (anonymous)
  ourcompute contrib                           choose which devices to contribute
  ourcompute strata-setup                      install the bundled Strata runtime (first run downloads the model)
  ourcompute run                               register, pull models, heartbeat
  ourcompute status                            show config + network stats`)
}

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	} else if runtime.GOOS == "darwin" {
		cmd = "dashboard" // bare launch: the full-screen live view you leave open
	}
	c := loadConfig()

	switch cmd {
	case "setup":
		runSetupTUI(c)
	case "dashboard":
		runDashboard(c)
	case "start":
		if err := serviceCtl("start"); err != nil {
			fmt.Println(err)
		} else {
			startServes(loadConfig())
			fmt.Println("started.")
		}
	case "stop":
		if err := serviceCtl("stop"); err != nil {
			fmt.Println(err)
		} else {
			stopServes()
			fmt.Println("stopped.")
		}
	case "gui":
		runGUI()
	case "detect":
		devs := detectGPUs()
		if len(devs) == 0 {
			fmt.Println("no devices detected (nvidia-smi / sysctl / rocm-smi all silent)")
			return
		}
		for _, d := range devs {
			tag := "too small (min 8 GB)"
			if d.Eligible {
				tag = d.runtimeLabel()
			}
			fmt.Printf("  %s — %d MB — %s\n", d.Name, d.VRAMMB, tag)
		}

	case "login":
		if len(args) < 3 {
			fmt.Println("usage: ourcompute login <handle> <passphrase>")
			return
		}
		handle, pw := args[1], args[2]
		out, err := post(c, "/api/login", map[string]interface{}{"handle": handle, "passphrase": pw})
		if err != nil {
			// not signed up yet — sign up; consent first (login-only users
			// already agreed when their account was created)
			fmt.Printf("This creates a new account. I agree to the Terms of Service and Privacy Policy\n  %s/terms · %s/privacy\n[y/N] ", siteURL, siteURL)
			var ans string
			fmt.Scanln(&ans)
			if !strings.HasPrefix(strings.ToLower(ans), "y") {
				fmt.Println("not agreed — not signing up")
				return
			}
			ch, n, perr := powSolve(c)
			if perr != nil {
				fmt.Println("pow failed:", perr)
				return
			}
			out, err = post(c, "/api/signup", map[string]interface{}{"handle": handle, "passphrase": pw,
				"challenge": ch, "nonce": n, "tos_agreed": true})
			if err != nil {
				fmt.Println("login/signup failed:", err)
				return
			}
			fmt.Println("signed up as", handle)
		} else {
			fmt.Println("signed in as", handle)
		}
		c.Token, c.Handle = out["token"].(string), handle
		if c.NodeID == "" {
			c.NodeID = newNodeID()
		}
		saveConfig(c)

	case "contrib":
		if c.Token == "" {
			fmt.Println("run `ourcompute login <handle> <passphrase>` first")
			return
		}
		devs := detectGPUs()
		for len(devs) == 0 {
			// boot race: the service can start before the GPU stack is ready —
			// wait for it instead of exiting and never coming back
			fmt.Println("no devices detected — retrying in 30s")
			time.Sleep(30 * time.Second)
			devs = detectGPUs()
		}
		var chosen []string
		for _, d := range devs {
			if !d.Eligible {
				fmt.Printf("  %s — %d MB — below 8 GB minimum, skipped\n", d.Name, d.VRAMMB)
				continue
			}
			fmt.Printf("  contribute %s (%d MB, will run %s)? [y/N] ", d.Name, d.VRAMMB, d.runtimeLabel())
			var ans string
			fmt.Scanln(&ans)
			if strings.ToLower(strings.TrimSpace(ans)) == "y" {
				chosen = append(chosen, d.Name)
			}
		}
		c.Contributed = chosen
		saveConfig(c)
		fmt.Println("saved. run `ourcompute run` to join the community.")

	case "run":
		if c.Token == "" {
			fmt.Println("run `ourcompute login <handle> <passphrase>` first")
			return
		}
		devs := detectGPUs()
		if len(devs) == 0 {
			fmt.Println("no devices detected")
			return
		}
		// pull models for contributed GPUs (ollama devices only; strata
		// models are installed once via `strata-setup`)
		if ollamaReady() {
			for _, d := range devs {
				if d.Eligible && contributed(c, d.Name) && d.Model != "" && d.Runtime != "strata" {
					if err := ollamaPull(d.Model); err != nil {
						fmt.Println("pull failed:", err)
					}
				}
			}
		} else {
			fmt.Println("warning: ollama not running — models will pull when it starts")
		}
		// register
		body := map[string]interface{}{
			"node_id": c.NodeID, "hostname": hostname(),
			"os": runtime.GOOS, "arch": runtime.GOARCH, "client": "node-" + version,
			"devices": devicesPayload(c, devs),
		}
		if _, err := post(c, "/api/register", body); err != nil {
			fmt.Println("register failed:", err)
			return
		}
		fmt.Printf("node %s registered to %s — heartbeating. ctrl-c to stop.\n", c.NodeID, c.Handle)
		go warmOllama(c)
		go p2pLoop(c)
		hbErr := time.Time{}
		for {
			resp, err := post(c, "/api/heartbeat", map[string]interface{}{
				"node_id": c.NodeID, "devices": devicesPayload(c, detectGPUs()),
			})
			if err != nil {
				// don't go silent for hours on a broken token or a flaky network
				if time.Since(hbErr) > time.Minute {
					hbErr = time.Now()
					fmt.Printf("[%s] heartbeat failed: %v\n", time.Now().Format("15:04:05"), err)
				}
			} else {
				if cmd, _ := resp["cmd"].(string); cmd == "stop" {
					fmt.Println("stop requested from your account — stopping")
					serviceCtl("stop")
					stopServes()
					return
				}
				peers, _ := resp["peers"].([]interface{})
				tip, _ := resp["tip"].(string)
				if len(peers) != c.Peers || tip != c.Tip {
					c.Peers = len(peers)
					c.Tip = tip
					saveConfig(c)
				}
				tasks, _ := resp["tasks"].([]interface{})
				for _, t := range tasks {
					if tm, _ := t.(map[string]interface{}); tm != nil {
						go runTask(c, tm) // a slow generation must not stall the heartbeat
					}
				}
			}
			time.Sleep(30 * time.Second)
		}

	case "strata-setup":
		// one-time install of the bundled Strata runtime for this machine's plan
		devs := detectGPUs()
		chosen := make([]bool, len(devs))
		for i, d := range devs {
			chosen[i] = d.Eligible
		}
		cfg := loadConfig()
		groups := serveGroups(cfg, chosen, devs, cfg.AllocGB)
		if len(groups) == 0 {
			fmt.Println("this machine's plan does not call for strata (needs 12 GB VRAM + 32 GB RAM)")
			return
		}
		for _, sv := range groups {
			if sv.Adopted {
				continue // an instance already running on its own port
			}
			if err := strataSetup(strataDir(), sv); err != nil {
				fmt.Println("strata setup failed:", err)
			}
		}

	case "status":
		fmt.Printf("OURCOMPUTE NODE — dashboard\n")
		fmt.Printf("node: %s  handle: %s  contributed: %d\n", c.NodeID, c.Handle, len(c.Contributed))
		tip := c.Tip
		if len(tip) > 12 {
			tip = tip[:12] + "…"
		}
		if tip == "" {
			tip = "—"
		}
		fmt.Printf("peers: %d  ledger tip: %s\n", c.Peers, tip)
		if gpus := gpuStats(); len(gpus) > 0 {
			fmt.Println("Devices:")
			for _, g := range gpus {
				fmt.Printf("  %s — %d%% util — %d/%d MB\n", g["name"], g["util"], g["used"], g["total"])
			}
		}
		out, err := post(c, "/api/node/tasks", map[string]interface{}{"node_id": c.NodeID})
		if err != nil {
			fmt.Println("tasks:", err)
			return
		}
		tasks, _ := out["tasks"].([]interface{})
		if len(tasks) == 0 {
			fmt.Println("tasks: none yet")
			return
		}
		fmt.Println("tasks:")
		for _, t := range tasks {
			tm, _ := t.(map[string]interface{})
			ts := "—"
			if v, ok := tm["tok_s"].(float64); ok {
				ts = fmt.Sprintf("%.1f tok/s", v)
			}
			fmt.Printf("  #%v  %-8s  %-14v  %-14v  %s\n", tm["id"], tm["status"], nz(tm["model"]), nz(tm["summary"]), ts)
		}

	default:
		usage()
	}
}

// nz: a blank for nil/empty values in the status table.
func nz(v interface{}) string {
	if v == nil {
		return "—"
	}
	if s, ok := v.(string); ok && s == "" {
		return "—"
	}
	return fmt.Sprint(v)
}

func contributed(c *Config, name string) bool {
	for _, n := range c.Contributed {
		if n == name {
			return true
		}
	}
	return false
}

// runTask: execute one dispatched task in its own goroutine, so a slow
// generation never stalls the heartbeat loop (a stalled heartbeat makes the
// node look offline and stalls everything behind it).
func runTask(c *Config, tm map[string]interface{}) {
	id, _ := tm["id"].(float64)
	model, _ := tm["model"].(string)
	summary, _ := tm["summary"].(string)
	prompt, _ := tm["prompt"].(string)
	fmt.Printf("[%s] task #%d: %s\n", time.Now().Format("15:04:05"), int(id), summary)
	var tokens int
	var tokS float64
	var text, thinking string
	var err error
	if msgs, ok := tm["messages"].([]interface{}); ok && len(msgs) > 0 {
		var mm []map[string]interface{}
		for _, m := range msgs {
			if mp, ok := m.(map[string]interface{}); ok {
				mm = append(mm, mp)
			}
		}
		tokens, tokS, text, thinking, err = generateMessages(c, model, mm)
	} else {
		tokens, tokS, text, thinking, err = generate(c, model, prompt)
	}
	status := "done"
	if err != nil {
		status = "failed"
		fmt.Printf("  task #%d failed: %v\n", int(id), err)
	} else {
		fmt.Printf("  task #%d done: %d tokens, %.1f tok/s\n", int(id), tokens, tokS)
	}
	var util, vramUsed int
	for _, g := range gpuStats() {
		util, _ = g["util"].(int)
		vramUsed, _ = g["used"].(int)
	}
	post(c, "/api/task/result", map[string]interface{}{
		"node_id": c.NodeID, "task_id": int(id), "status": status,
		"tokens_out": tokens, "tok_s": tokS, "gpu_util": util, "vram_used_mb": vramUsed,
		"response": text, "thinking": thinking,
	})
}
