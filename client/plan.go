// plan.go — best-fit hosting: which runtime and which model fit the hardware.
// Two mechanisms: Ollama (the qwen3 dense tiers) and Strata (the bundled
// Qwen3.8-Flash-Next MoE runtime, OpenAI-compatible on :8080). The ladder is
// mid-line between conservative and aggressive: the size Strata's own docs
// recommend for the memory class, not the largest that barely fits.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// strataFamily is the model name strata devices report to the cloud; the
// quant itself is tracked locally (it varies per machine).
const strataFamily = "qwen3.8-flash-next"

// qwen4Family is the second Strata family: Qwen4-35B-A3B, its per-card packs.
const qwen4Family = "qwen4-35b-a3b"

const strataPortDefault = 8080

// strataPort: the local Strata server's port (config override for boxes that
// run it elsewhere, like this one on :8081).
func strataPort(c *Config) int {
	if c != nil && c.StrataPort > 0 {
		return c.StrataPort
	}
	return strataPortDefault
}

// planFor picks the hosting mechanism, the model name reported to the cloud,
// and the local quant — Strata's own fit rule (docs/MODELS.md), Qwen-only:
// the Flash-Next RAM ladder for big machines, the Qwen4 packs by card size,
// Ollama only below Strata's floor (a 6 GB card / a 16 GB Mac).
func planFor(vramMB, ramGB int) (rt, reported, quant string) {
	if runtime.GOOS == "darwin" {
		// Apple Silicon: unified memory — the pack has to fit the pool.
		switch {
		case ramGB >= 96:
			return "strata", strataFamily, "iq2_xs"
		case ramGB >= 64:
			return "strata", qwen4Family, "ultra"
		case ramGB >= 32:
			return "strata", qwen4Family, "balanced"
		case ramGB >= 16:
			return "strata", qwen4Family, "compact"
		}
		if vramMB >= minVRAMMB {
			return "ollama", modelFor(vramMB), ""
		}
		return "", "", ""
	}
	if vramMB < 6000 {
		return "", "", ""
	}
	// Flash-Next RAM ladder: the big MoE, sized by whole-machine memory (the
	// experts stream through it). Needs a card that can hold a real share.
	if vramMB >= 16000 && ramGB >= 32 {
		switch {
		case ramGB >= 160:
			return "strata", strataFamily, "ud-q4_k_xl"
		case ramGB >= 112:
			return "strata", strataFamily, "ud-iq4_xs"
		case ramGB >= 80:
			return "strata", strataFamily, "iq3_s"
		case ramGB >= 48:
			return "strata", strataFamily, "iq2_xs"
		default:
			return "strata", strataFamily, "coder"
		}
	}
	// Qwen4-35B-A3B: Strata's per-card packs, their fit table's floors.
	switch {
	case vramMB >= 32000:
		return "strata", qwen4Family, "ultra"
	case vramMB >= 22000:
		return "strata", qwen4Family, "gsq-rco-q4_k_s"
	case vramMB >= 20000:
		return "strata", qwen4Family, "gsq-rco-q3_k_xl"
	case vramMB >= 18000:
		return "strata", qwen4Family, "gsq-rco-q3_k"
	case vramMB >= 15000:
		return "strata", qwen4Family, "gsq-rco-q3_k_xxs"
	case vramMB >= 12000:
		if ramGB >= 64 {
			return "strata", qwen4Family, "gsq-rco-q3_k_xxs" // streaming builds want ~64 GB
		}
		return "strata", qwen4Family, "compact"
	case ramGB >= 64:
		return "strata", qwen4Family, "gsq-rco-q2_k_xl" // 6-8 GB cards with big RAM
	}
	if vramMB >= minVRAMMB {
		return "ollama", modelFor(vramMB), ""
	}
	return "", "", ""
}

// setupArgs: the setup script's --family/--model pair for a plan quant.
// Strata's setup keeps its model names in exact case; the client stores them
// lowercase and spells them out here.
func setupArgs(quant string) []string {
	switch {
	case quant == "coder":
		return []string{"--family", "coder", "--model", "IQ1_M"}
	case strings.HasPrefix(quant, "ud-"):
		return []string{"--family", "unsloth", "--model", strings.ToUpper(quant)}
	case strings.HasPrefix(quant, "gsq-rco-"):
		return []string{"--family", qwen4Family, "--model", strings.ToUpper(quant)}
	case quant == "compact":
		return []string{"--family", qwen4Family, "--model", "Compact"}
	case quant == "balanced":
		return []string{"--family", qwen4Family, "--model", "Balanced"}
	case quant == "ultra":
		return []string{"--family", qwen4Family, "--model", "Ultra"}
	default: // the Flash-Next ISTA sizes (q2_0, iq2_xs, iq3_xxs, iq3_s)
		return []string{"--model", strings.ToUpper(quant)}
	}
}

// strataServe: one Strata serve — the GPU group it owns, the quant it serves,
// the port it answers on. The client runs one per group (multi-instance) and
// forwards tasks to the right one. An adopted serve is an already-running
// instance the client just forwards to (its setup is the owner's business).
type strataServe struct {
	Gpus     []int  `json:"gpus"`
	Family   string `json:"family"`
	Quant    string `json:"quant"`
	Port     int    `json:"port"`
	BudgetGB int    `json:"budget_gb,omitempty"`
	Adopted  bool   `json:"adopted,omitempty"`
}

// serveGroups: the serves this machine should run — config pins first (an
// explicit serve for a named device group), then the adopted instance, then
// the ladder's groups from the chosen devices (devices with the same
// family+quant share one serve). Ports: pins and the adopted instance keep
// their own; ladder serves start at strataPortDefault and count up.
func serveGroups(c *Config, chosen []bool, devs []Device, allocGB int) []strataServe {
	var out []strataServe
	pins := configPins(c)
	for _, p := range pins {
		out = append(out, p)
	}
	pinnedPort := map[int]bool{}
	for _, p := range pins {
		pinnedPort[p.Port] = true
	}
	if c != nil && c.StrataPort > 0 && !pinnedPort[c.StrataPort] {
		out = append(out, strataServe{Family: strataFamily, Port: c.StrataPort, Adopted: true})
	}
	pinned := map[int]bool{}
	for _, p := range pins {
		for _, g := range p.Gpus {
			pinned[g] = true
		}
	}
	byKey := map[string]*strataServe{}
	var order []string
	next := strataPortDefault
	if c != nil && (c.StrataPort == next || len(configPins(c)) > 0) {
		next++
	}
	for i, d := range devs {
		if !chosen[i] || !d.Eligible || pinned[i] {
			continue
		}
		rt, reported, quant := planFor(d.VRAMMB, c.AllocGB)
		if rt != "strata" {
			continue
		}
		key := reported + "|" + quant
		sv, ok := byKey[key]
		if !ok {
			sv = &strataServe{Family: reported, Quant: quant, Port: next, BudgetGB: allocGB}
			next++
			byKey[key] = sv
			order = append(order, key)
		}
		sv.Gpus = append(sv.Gpus, i)
	}
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

// configPins: the config's explicit serves (this box's 3060 runs IQ2_XS by
// the owner's choice, not the ladder's).
func configPins(c *Config) []strataServe {
	if c == nil {
		return nil
	}
	return c.StrataServes
}

// serveForDevice: the serve covering device index i (a pin, else the ladder
// group it falls in). "" family when the device is not a strata device.
func serveForDevice(c *Config, i int, devs []Device, allocGB int) strataServe {
	for _, p := range configPins(c) {
		for _, g := range p.Gpus {
			if g == i {
				return p
			}
		}
	}
	rt, reported, quant := planFor(devs[i].VRAMMB, allocGB)
	if rt != "strata" {
		return strataServe{}
	}
	return strataServe{Family: reported, Quant: quant, Port: strataPort(c)}
}

// serveForModel: which serve answers a task for this model. All serves of the
// family that are up take turns (the adopted instance first — it is already
// loaded); if none answer, the first configured port of the family.
var serveTurn int

func serveForModel(c *Config, model string) int {
	fam := strataFamily
	if strings.HasPrefix(model, qwen4Family) {
		fam = qwen4Family
	}
	var up, any []int
	for _, s := range serveGroups(c, nil, nil, c.AllocGB) {
		if s.Family != fam {
			continue
		}
		if s.Adopted {
			up = append([]int{s.Port}, up...) // adopted first
			any = append([]int{s.Port}, any...)
		} else {
			up = append(up, s.Port)
			any = append(any, s.Port)
		}
	}
	var pool []int
	for _, p := range up {
		if strataUpPort(p) {
			pool = append(pool, p)
		}
	}
	if len(pool) == 0 {
		pool = any
	}
	if len(pool) == 0 {
		return strataPort(c)
	}
	serveTurn = (serveTurn + 1) % len(pool)
	return pool[serveTurn%len(pool)]
}

// totalRAMGB: whole-machine memory (Strata's MoE experts stream through it).
// Darwin branch lives in gui.go's heritage; extended here for all platforms.
func totalRAMGB() int {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		var n int
		if err == nil {
			fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &n)
		}
		return n / 1024 / 1024 / 1024
	case "windows":
		out, err := exec.Command("wmic", "ComputerSystem", "get", "TotalPhysicalMemory", "/value").Output()
		if err != nil {
			out, err = exec.Command("powershell", "-NoProfile", "-Command",
				"(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory").Output()
		}
		var n int
		if err == nil {
			fmt.Sscanf(strings.TrimSpace(string(out)), "TotalPhysicalMemory=%d", &n)
			if n == 0 {
				fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &n)
			}
		}
		return n / 1024 / 1024 / 1024
	default: // linux and friends
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				var kb int
				fmt.Sscanf(line, "MemTotal: %d kB", &kb)
				return kb / 1024 / 1024
			}
		}
	}
	return 0
}

// strataDir returns the bundled Strata tree (installer layout), or "" if absent.
func strataDir() string {
	var cands []string
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		switch runtime.GOOS {
		case "darwin":
			// OURCOMPUTE.app/Contents/Resources/bin/ourcompute-node → Resources/strata
			cands = append(cands, filepath.Join(filepath.Dir(filepath.Dir(exe)), "strata"))
		case "windows":
			cands = append(cands, filepath.Join(filepath.Dir(exe), "resources", "strata"))
		default:
			cands = append(cands, filepath.Join(filepath.Dir(exe), "resources", "strata"))
		}
		cands = append(cands, filepath.Join(filepath.Dir(exe), "strata"))
	}
	cands = append(cands, "strata")
	for _, c := range cands {
		if _, err := os.Stat(filepath.Join(c, "setup.sh")); err == nil {
			return c
		}
	}
	return ""
}

// strataSetUp: the tree has a venv, i.e. setup ran here once (0.2.x keeps it
// under terminal/; older trees at the root).
func strataSetUp(dir string) bool {
	if dir == "" {
		return false
	}
	for _, py := range []string{
		"terminal/.venv/bin/python", "terminal/.venv\\Scripts\\python.exe",
		".venv/bin/python", ".venv\\Scripts\\python.exe",
	} {
		if _, err := os.Stat(filepath.Join(dir, py)); err == nil {
			return true
		}
	}
	return false
}

// setupScript: the bundled tree's entry point (setup.sh everywhere but
// Windows, where it is START-HERE.bat).
func setupScript(dir string) string {
	name := "setup.sh"
	if runtime.GOOS == "windows" {
		name = "START-HERE.bat"
	}
	return filepath.Join(dir, name)
}

func strataUp(c *Config) bool { return strataUpPort(strataPort(c)) }

func strataUpPort(port int) bool {
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(
		"http://127.0.0.1:" + strconv.Itoa(port) + "/v1/models")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200
}

// strataStart launches the bundled Strata serve for one group (setup's
// "later runs just start it" path) detached, logging under the config dir.
// No-op when up. A group with its own quant/port gets them passed so setup
// starts that serve, not the tree's default one.
func strataStart(dir string, sv strataServe) error {
	if !strataSetUp(dir) {
		return fmt.Errorf("strata not set up yet — run `strata-setup` first")
	}
	setup := setupScript(dir)
	if _, err := os.Stat(setup); err != nil {
		return fmt.Errorf("no setup script in the bundled tree")
	}
	args := []string{"--yes"}
	if sv.Quant != "" {
		args = append(args, setupArgs(sv.Quant)...)
	}
	if sv.Port > 0 && sv.Port != strataPortDefault {
		args = append(args, "--port", strconv.Itoa(sv.Port))
	}
	if len(sv.Gpus) == 1 {
		args = append(args, "--gpu", strconv.Itoa(sv.Gpus[0]))
	} else if len(sv.Gpus) > 1 {
		gs := make([]string, 0, len(sv.Gpus))
		for _, g := range sv.Gpus {
			gs = append(gs, strconv.Itoa(g))
		}
		args = append(args, "--gpus", strings.Join(gs, ","))
	}
	logf, _ := os.OpenFile(filepath.Join(configDir(), "strata.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	cmd := exec.Command(setup, args...)
	cmd.Dir = dir
	if logf != nil {
		cmd.Stdout = logf
		cmd.Stderr = logf
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if sv.Port > 0 {
		os.WriteFile(filepath.Join(configDir(), fmt.Sprintf("serve-%d.pid", sv.Port)),
			[]byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	}
	go cmd.Wait()
	return nil
}

// strataSetup runs the bundled installer for one serve group (venv, deps,
// model download — tens of GB, so it's an explicit command, not an accident).
func strataSetup(dir string, sv strataServe) error {
	if dir == "" {
		return fmt.Errorf("no bundled strata tree (installer build only)")
	}
	setup := setupScript(dir)
	if _, err := os.Stat(setup); err != nil {
		return fmt.Errorf("no setup script in the bundled tree")
	}
	fmt.Printf("strata setup (%s) — this downloads the model on first run and can take a while\n", sv.Quant)
	args := append([]string{"--yes"}, setupArgs(sv.Quant)...)
	if len(sv.Gpus) == 1 {
		args = append(args, "--gpu", strconv.Itoa(sv.Gpus[0]))
	} else if len(sv.Gpus) > 1 {
		gs := make([]string, 0, len(sv.Gpus))
		for _, g := range sv.Gpus {
			gs = append(gs, strconv.Itoa(g))
		}
		args = append(args, "--gpus", strings.Join(gs, ","))
	}
	if sv.Port > 0 && sv.Port != strataPortDefault {
		args = append(args, "--port", strconv.Itoa(sv.Port))
	}
	if sv.BudgetGB > 0 {
		args = append(args, "--resident-budget-gib", strconv.Itoa(sv.BudgetGB))
	}
	cmd := exec.Command(setup, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// strataGenerate runs one inference job through the local Strata server
// (OpenAI-compatible API; the server serves whatever quant it loaded).
func strataGenerate(c *Config, model, prompt string) (int, float64, string, string, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"model":    "strata",
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		"max_tokens": 2048,
	})
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post(
		"http://127.0.0.1:"+strconv.Itoa(serveForModel(c, model))+"/v1/chat/completions",
		"application/json", bytes.NewReader(body))
	if err != nil {
		return 0, 0, "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, 0, "", "", err
	}
	if len(out.Choices) == 0 {
		return 0, 0, "", "", fmt.Errorf("no completion from strata")
	}
	return out.Usage.CompletionTokens, 0, out.Choices[0].Message.Content,
		out.Choices[0].Message.ReasoningContent, nil
}

// stopServes: take down the serves this client owns (the pidfiles setup left
// behind). The service is stopped first so it can't pull them back up.
func stopServes() {
	pids, _ := filepath.Glob(filepath.Join(configDir(), "serve-*.pid"))
	for _, p := range pids {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if pid > 0 {
			if proc, err := os.FindProcess(pid); err == nil {
				proc.Kill()
			}
			os.Remove(p)
		}
	}
}

// startServes: bring the client-owned serves up (the service's engine loop
// does this too; this is the CLI's `ourcompute start` path).
func startServes(c *Config) {
	if !strataSetUp(strataDir()) {
		return
	}
	devs := detectGPUs()
	set := map[string]bool{}
	for _, n := range c.Contributed {
		set[n] = true
	}
	chosen := make([]bool, len(devs))
	for i, d := range devs {
		chosen[i] = set[d.Name]
	}
	for _, sv := range serveGroups(c, chosen, devs, c.AllocGB) {
		if sv.Adopted || strataUpPort(sv.Port) {
			continue
		}
		strataStart(strataDir(), sv)
	}
}

// downloadGB: roughly what each planned model downloads from the feed
// (Strata's setup table, rounded up; the qwen4 packs build from the family's
// base download, so they all carry its size). A warning, not an invoice —
// ollama tags are small enough to skip.
var downloadGB = map[string]int{
	"coder": 59, "q2_0": 67, "iq2_xs": 68, "iq3_xxs": 76, "iq3_s": 84,
	"ud-iq4_xs": 94, "ud-q4_k_xl": 112, "ud-q5_k_xl": 159, "ud-q6_k_xl": 170, "q8_0": 189,
	"compact": 70, "balanced": 70, "ultra": 70,
	"gsq-rco-q2_k_xl": 70, "gsq-rco-q3_k_xxs": 70, "gsq-rco-q3_k_xl": 70,
	"gsq-rco-q4_k_s": 70, "gsq-rco-q4_k_m": 70, "gsq-rco-q5_k_m": 70,
	"gsq-rco-q6_k_xl": 70, "gsq-rco-q8_0": 70,
}

// strataSettingsDataDir: the data folder Strata's own settings point at —
// the same settings.json its setup reads (%APPDATA%\Strata\ on Windows,
// $XDG_CONFIG_HOME/strata or ~/.config/strata elsewhere). Empty when unset.
func strataSettingsDataDir() string {
	var p string
	if runtime.GOOS == "windows" {
		base := os.Getenv("APPDATA")
		if base == "" {
			home, _ := os.UserHomeDir()
			base = filepath.Join(home, "AppData", "Roaming")
		}
		p = filepath.Join(base, "Strata", "settings.json")
	} else {
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			home, _ := os.UserHomeDir()
			if home == "" {
				return ""
			}
			base = filepath.Join(home, ".config")
		}
		p = filepath.Join(base, "strata", "settings.json")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var s struct {
		DataDir string `json:"data_dir"`
	}
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	return s.DataDir
}

// modelsDirs: every place the setup might keep model files, best guess first:
// the data folder its settings point at, the Strata-data folder next to the
// tree, then the older per-user locations. Files downloaded under an earlier
// setting still count, so modelPresent checks all of them.
func modelsDirs() []string {
	var cands []string
	if d := strataSettingsDataDir(); d != "" {
		cands = append(cands, d)
	}
	if sd := strataDir(); sd != "" {
		cands = append(cands, filepath.Join(filepath.Dir(sd), "Strata-data"), filepath.Join(sd, "data"))
	}
	if home, _ := os.UserHomeDir(); home != "" {
		cands = append(cands,
			filepath.Join(home, "Strata-data"),
			filepath.Join(home, ".local", "share", "strata"))
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		cands = append(cands, filepath.Join(d, "strata"))
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range cands {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// modelsDirGuess: where the setup keeps its models — the data folder its
// settings point at (where new downloads go), else the first candidate that
// exists.
func modelsDirGuess() string {
	if d := strataSettingsDataDir(); d != "" {
		return d
	}
	for _, c := range modelsDirs() {
		if fi, err := os.Stat(c); err == nil && fi.IsDir() {
			return c
		}
	}
	if home, _ := os.UserHomeDir(); home != "" {
		return home
	}
	return "."
}

// modelFingerprint: a fast content fingerprint of a quant's model files —
// size + head/tail hash per shard, so a swapped file changes it without us
// hashing 60+ GB at startup. Empty when the dir can't be found.
func modelFingerprint(quant string) string {
	if quant == "" {
		return ""
	}
	dir := filepath.Join(modelsDirGuess(), "models", strings.ToUpper(quant))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".gguf") {
			files = append(files, e.Name())
		}
	}
	if len(files) == 0 {
		return ""
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		p := filepath.Join(dir, f)
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		head, tail := headTailHash(p)
		fmt.Fprintf(h, "%s:%d:%s:%s\n", f, fi.Size(), head, tail)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// headTailHash: sha256 of the first and last 1 MiB of a file — enough that a
// swapped file differs without reading the whole thing.
func headTailHash(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	fi, _ := f.Stat()
	read := func(off int64) string {
		if off < 0 {
			off = 0
		}
		f.Seek(off, 0)
		buf := make([]byte, 1048576)
		n, _ := f.Read(buf)
		s := sha256.Sum256(buf[:n])
		return hex.EncodeToString(s[:])
	}
	sz := fi.Size()
	return read(0), read(sz - 1048576)
}

// modelPresent: does the setup already have this model's files (so it won't
// re-download)? Checks the models and packs folders of every candidate data
// dir — files downloaded under an earlier setting still count.
func modelPresent(quant string) bool {
	args := setupArgs(quant)
	name := ""
	for i, a := range args {
		if a == "--model" && i+1 < len(args) {
			name = args[i+1]
		}
	}
	if name == "" {
		return false
	}
	for _, md := range modelsDirs() {
		for _, sub := range []string{"models", "packs"} {
			for _, n := range []string{name, strings.ToLower(name)} {
				if ents, err := os.ReadDir(filepath.Join(md, sub, n)); err == nil && len(ents) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// diskShortfall: GB of downloads the setup hasn't done yet, and GB free on
// the filesystem it would write to (have < 0 = unknown).
func diskShortfall(c *Config, chosen []bool, devs []Device, allocGB int) (int, int) {
	need := 0
	for _, sv := range serveGroups(c, chosen, devs, allocGB) {
		if sv.Adopted || sv.Quant == "" || modelPresent(sv.Quant) {
			continue
		}
		need += downloadGB[sv.Quant]
	}
	if need == 0 {
		return 0, 0
	}
	return need, freeGBOn(modelsDirGuess())
}

// runtimeLabel: "ollama qwen3:8b" / "strata qwen3.8-flash-next (iq2_xs)".
func (d Device) runtimeLabel() string {
	if d.Quant != "" {
		return d.Runtime + " " + d.Model + " (" + d.Quant + ")"
	}
	return d.Runtime + " " + d.Model
}

// generate routes a task to the runtime that serves its model.
func generate(c *Config, model, prompt string) (int, float64, string, string, error) {
	if strings.HasPrefix(model, strataFamily) || strings.HasPrefix(model, qwen4Family) {
		return strataGenerate(c, model, prompt)
	}
	return ollamaGenerate(model, prompt)
}

// generateMessages: same as strataGenerate but takes the full OpenAI-format
// messages array (content may be a multimodal part list with an image_url),
// so a picture rides through to the vision reader. Only vision families get
// here with images; the backend steers image turns to them.
func generateMessages(c *Config, model string, messages []map[string]interface{}) (int, float64, string, string, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"model":      "strata",
		"messages":   messages,
		"max_tokens": 2048,
	})
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post(
		"http://127.0.0.1:"+strconv.Itoa(serveForModel(c, model))+"/v1/chat/completions",
		"application/json", bytes.NewReader(body))
	if err != nil {
		return 0, 0, "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, 0, "", "", err
	}
	if len(out.Choices) == 0 {
		return 0, 0, "", "", fmt.Errorf("no completion from strata")
	}
	return out.Usage.CompletionTokens, 0, out.Choices[0].Message.Content,
		out.Choices[0].Message.ReasoningContent, nil
}
