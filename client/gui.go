// gui.go — the app layer. A local web dashboard (ExpressVPN-style power toggle)
// plus the engine it drives: allocate memory, ensure Ollama, pull the model,
// register, heartbeat, execute assigned tasks. Double-click the .app to run it.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

var gui struct {
	mu        sync.Mutex
	cfg       *Config
	on        bool
	started   time.Time
	tokens    int
	lastTokS  float64
	lastTask  string
	pulling    string
	pullCancel context.CancelFunc
	pullCache  map[string]bool
	ollama    bool
	pulled    bool
	allocGB   int
	peers     int
	tip       string
	silicon   bool
	totalGB   int
	model     string
}

func ollamaAPI(path string, body interface{}, timeout time.Duration) (map[string]interface{}, error) {
	b, _ := json.Marshal(body)
	resp, err := (&http.Client{Timeout: timeout}).Post("http://127.0.0.1:11434"+path,
		"application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func ollamaAPICtx(ctx context.Context, path string, body interface{}, timeout time.Duration) (map[string]interface{}, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:11434"+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func ollamaTags(timeout time.Duration) (map[string]interface{}, error) {
	resp, err := (&http.Client{Timeout: timeout}).Get("http://127.0.0.1:11434/api/tags")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func ollamaUp() bool {
	_, err := ollamaTags(2 * time.Second)
	return err == nil
}

func ollamaHas(model string) bool {
	out, err := ollamaTags(3 * time.Second)
	if err != nil {
		return false
	}
	list, _ := out["models"].([]interface{})
	for _, m := range list {
		mm, _ := m.(map[string]interface{})
		if name, _ := mm["name"].(string); name == model || name == model+":latest" {
			return true
		}
	}
	return false
}

func openBrowser(url string) {
	switch runtime.GOOS {
	case "darwin":
		exec.Command("open", url).Start()
	case "windows":
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	default:
		if p, err := exec.LookPath("xdg-open"); err == nil {
			exec.Command(p, url).Start()
		}
	}
}

// guiDevices: what this node offers when the toggle is on.
// Apple Silicon: one virtual device from the allocation. Otherwise: detected GPUs.
func guiDevices(c *Config) []Device {
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		gui.mu.Lock()
		gb := gui.allocGB
		gui.mu.Unlock()
		if gb < 8 {
			return nil
		}
		rt, model, quant := planFor(gb*1024, totalRAMGB())
		return []Device{{Name: fmt.Sprintf("Apple Silicon (%s)", runtime.GOARCH),
			VRAMMB: gb * 1024, Eligible: true, Contributed: true,
			Runtime: rt, Quant: quant, Model: model}}
	}
	var out []Device
	for _, d := range detectGPUs() {
		if d.Eligible {
			d.Contributed = true
			out = append(out, d)
		}
	}
	return out
}

// engineLoop: register, heartbeat, execute. Runs while the toggle is on.
func engineLoop(c *Config, stop <-chan struct{}) {
	for {
		devs := guiDevices(c)
		if len(devs) == 0 {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}
		up := ollamaUp()
		// strata: bring each serve group up if this machine has it set up
		// (adopted groups are the owner's instance — we only forward to them)
		if strataSetUp(strataDir()) {
			chosen := make([]bool, len(devs))
			for i := range chosen {
				chosen[i] = true
			}
			for _, sv := range serveGroups(c, chosen, devs, c.AllocGB) {
				if !sv.Adopted && !strataUpPort(sv.Port) {
					strataStart(strataDir(), sv)
				}
			}
		}
		// ensure the model for each contributed device is pulled
		for _, d := range devs {
			if !up || d.Model == "" || d.Runtime == "strata" {
				continue
			}
			gui.mu.Lock()
			cached := gui.pullCache[d.Model]
			gui.mu.Unlock()
			if cached {
				continue
			}
			if ollamaHas(d.Model) {
				gui.mu.Lock()
				gui.pullCache[d.Model] = true
				gui.mu.Unlock()
				continue
			}
			ctx, cancel := context.WithCancel(context.Background())
			gui.mu.Lock()
			if gui.pullCancel != nil {
				gui.pullCancel()
			}
			gui.pullCancel = cancel
			gui.pulling = d.Model
			gui.mu.Unlock()
			go func(m string, cancel context.CancelFunc) {
				_, err := ollamaAPICtx(ctx, "/api/pull", map[string]interface{}{"name": m, "stream": false}, 30*time.Minute)
				cancel()
				if err != nil {
					return // cancelled or failed; the loop retries
				}
				gui.mu.Lock()
				gui.pullCache[m] = true
				if gui.pulling == m {
					gui.pulling = ""
				}
				gui.mu.Unlock()
			}(d.Model, cancel)
		}
		body := map[string]interface{}{
			"node_id": c.NodeID, "hostname": hostname(),
			"os": runtime.GOOS, "arch": runtime.GOARCH, "client": "node-" + version + "-gui",
			"devices": devicesPayload(c, devs),
		}
		if _, err := post(c, "/api/register", body); err != nil {
			fmt.Println("register failed:", err)
		}
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := post(c, "/api/heartbeat", map[string]interface{}{
				"node_id": c.NodeID, "devices": devicesPayload(c, devs),
			})
			if err == nil {
				peers, _ := resp["peers"].([]interface{})
				tip, _ := resp["tip"].(string)
				gui.mu.Lock()
				gui.peers = len(peers)
				gui.tip = tip
				gui.pulled = len(gui.pullCache) > 0
				gui.mu.Unlock()
				tasks, _ := resp["tasks"].([]interface{})
				for _, t := range tasks {
					tm, _ := t.(map[string]interface{})
					id, _ := tm["id"].(float64)
					model, _ := tm["model"].(string)
					summary, _ := tm["summary"].(string)
					prompt, _ := tm["prompt"].(string)
					fmt.Printf("[%s] task #%d: %s\n", time.Now().Format("15:04:05"), int(id), summary)
					tokens, tokS, text, _, err := generate(c, model, prompt)
					status := "done"
					if err != nil {
						status = "failed"
					} else {
						gui.mu.Lock()
						gui.tokens += tokens
						gui.lastTokS = tokS
						gui.lastTask = summary
						gui.mu.Unlock()
					}
					post(c, "/api/task/result", map[string]interface{}{
						"node_id": c.NodeID, "task_id": int(id), "status": status,
						"tokens_out": tokens, "tok_s": tokS, "response": text,
					})
				}
			}
			for i := 0; i < 30; i++ {
				select {
				case <-stop:
					return
				case <-time.After(time.Second):
				}
			}
		}
	}
}

var engineStop chan struct{}

func guiStateJSON(c *Config) map[string]interface{} {
	// Never call network or guiDevices() under the lock — they re-enter it.
	model, runtimeLabel := "", ""
	if d := guiDevices(c); len(d) > 0 {
		model = d[0].Model
		if d[0].Quant != "" {
			runtimeLabel = d[0].Runtime + " · " + d[0].Quant
		} else {
			runtimeLabel = d[0].Runtime
		}
	}
	sb := strataDir() != ""
	su := sb && strataUp(c)
	gui.mu.Lock()
	defer gui.mu.Unlock()
	up := gui.ollama
	uptime := 0
	if gui.on && !gui.started.IsZero() {
		uptime = int(time.Since(gui.started).Seconds())
	}
	return map[string]interface{}{
		"logged_in": c.Token != "", "handle": c.Handle,
		"platform": runtime.GOOS + "/" + runtime.GOARCH, "apple_silicon": runtime.GOOS == "darwin" && runtime.GOARCH == "arm64",
		"total_ram_gb": totalRAMGB(), "alloc_gb": gui.allocGB, "model": model,
		"runtime": runtimeLabel, "strata_bundled": sb, "strata_up": su,
		"ollama": up, "model_pulled": gui.pulled, "pulling": gui.pulling,
		"on": gui.on, "uptime_s": uptime, "tokens": gui.tokens,
		"peers": gui.peers, "tip": gui.tip, "last_task": gui.lastTask, "last_tok_s": gui.lastTokS,
	}
}

func runGUI() {
	c := loadConfig()
	if c.NodeID == "" {
		c.NodeID = newNodeID()
		saveConfig(c)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		gui.allocGB = 16
		if t := totalRAMGB(); t > 0 && t < 16 {
			gui.allocGB = t / 2 * 2
		}
	}
	if c.AllocGB >= 8 {
		gui.allocGB = c.AllocGB
		if t := totalRAMGB(); t > 0 && gui.allocGB > t {
			gui.allocGB = t
		}
	}
	if gui.pullCache == nil {
		gui.pullCache = map[string]bool{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write(dashboardHTML)
	})
	mux.HandleFunc("/local/state", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(guiStateJSON(c))
	})
	mux.HandleFunc("/local/login", func(w http.ResponseWriter, r *http.Request) {
		var j struct{ Handle, Passphrase string }
		json.NewDecoder(r.Body).Decode(&j)
		res, err := post(c, "/api/login", map[string]interface{}{"handle": j.Handle, "passphrase": j.Passphrase})
		if err != nil {
			ch, n, perr := powSolve(c)
			if perr != nil {
				http.Error(w, "no such handle — sign up first", 401)
				return
			}
			res, err = post(c, "/api/signup", map[string]interface{}{"handle": j.Handle, "passphrase": j.Passphrase,
				"challenge": ch, "nonce": n, "tos_agreed": true})
		}
		if err != nil || res["token"] == nil {
			http.Error(w, "no such handle — sign up first", 401)
			return
		}
		c.Token = res["token"].(string)
		c.Handle = j.Handle
		saveConfig(c)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	})
	mux.HandleFunc("/local/logout", func(w http.ResponseWriter, r *http.Request) {
		if engineStop != nil {
			close(engineStop)
			engineStop = nil
		}
		gui.on = false
		c.Token = ""
		c.Handle = ""
		c.On = false
		saveConfig(c)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	})
	mux.HandleFunc("/local/allocate", func(w http.ResponseWriter, r *http.Request) {
		var j struct{ GB int }
		json.NewDecoder(r.Body).Decode(&j)
		if j.GB >= 8 {
			if t := totalRAMGB(); t > 0 && j.GB > t {
				j.GB = t
			}
			gui.mu.Lock()
			if j.GB != gui.allocGB {
				gui.allocGB = j.GB
				if gui.pullCancel != nil {
					gui.pullCancel()
					gui.pullCancel = nil
				}
				gui.pulling = ""
			}
			gui.mu.Unlock()
			c.AllocGB = j.GB
			saveConfig(c)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	})
	mux.HandleFunc("/local/toggle", func(w http.ResponseWriter, r *http.Request) {
		var j struct{ On bool }
		json.NewDecoder(r.Body).Decode(&j)
		if j.On && engineStop == nil {
			engineStop = make(chan struct{})
			gui.on = true
			gui.started = time.Now()
			go engineLoop(c, engineStop)
		} else if !j.On && engineStop != nil {
			close(engineStop)
			engineStop = nil
			gui.on = false
			gui.mu.Lock()
			if gui.pullCancel != nil {
				gui.pullCancel()
				gui.pullCancel = nil
			}
			gui.pulling = ""
			gui.mu.Unlock()
		}
		c.On = j.On
		saveConfig(c)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "on": gui.on})
	})
	go func() {
		for {
			up := ollamaUp()
			gui.mu.Lock()
			gui.ollama = up
			gui.mu.Unlock()
			time.Sleep(10 * time.Second)
		}
	}()
	ln, err := net.Listen("tcp", "127.0.0.1:41143")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Println("gui: no port:", err)
			return
		}
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	fmt.Println("OURCOMPUTE node gui:", url)
	if os.Getenv("OURCOMPUTE_NO_BROWSER") != "" {
		os.WriteFile(filepath.Join(configDir(), "gui_port"), []byte(fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)), 0o600)
	} else {
		go func() { time.Sleep(400 * time.Millisecond); openBrowser(url) }()
	}
	if c.On && c.Token != "" {
		engineStop = make(chan struct{})
		gui.on = true
		gui.started = time.Now()
		go engineLoop(c, engineStop)
	}
	http.Serve(ln, mux)
}
