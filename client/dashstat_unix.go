//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// ramUsedGB: linux reads /proc/meminfo; darwin approximates Activity
// Monitor's "Memory Used" (active + wired + compressed) from vm_stat.
func ramUsedGB() float64 {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		var total, avail float64
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			v, _ := strconv.ParseFloat(f[1], 64)
			switch f[0] {
			case "MemTotal:":
				total = v
			case "MemAvailable:":
				avail = v
			}
		}
		if total > 0 {
			return (total - avail) / 1048576
		}
		return 0
	}
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return 0
	}
	ps := 16384.0 // Apple Silicon default; parsed from the header if present
	if i := strings.Index(string(out), "page size of "); i >= 0 {
		var n float64
		if _, err := fmt.Sscanf(string(out)[i:], "page size of %f bytes", &n); err == nil && n > 0 {
			ps = n
		}
	}
	total := 0.0
	if o, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
		v, _ := strconv.ParseFloat(strings.TrimSpace(string(o)), 64)
		total = v / (1024 * 1024 * 1024)
	}
	pages := map[string]float64{}
	for _, l := range strings.Split(string(out), "\n") {
		if !strings.Contains(l, ":") {
			continue
		}
		name := strings.SplitN(l, ":", 2)[0]
		rest := strings.TrimSuffix(strings.TrimSpace(strings.SplitN(l, ":", 2)[1]), ".")
		v, err := strconv.ParseFloat(rest, 64)
		if err == nil {
			pages[name] = v
		}
	}
	used := (pages["Pages active"] + pages["Pages wired down"] + pages["Pages occupied by compressor"]) * ps / (1024 * 1024 * 1024)
	if total > 0 && used > total {
		used = total
	}
	return used
}

func loadAvg() [3]float64 {
	var l [3]float64
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return l
		}
		f := strings.Fields(string(b))
		for i := 0; i < 3 && i < len(f); i++ {
			l[i], _ = strconv.ParseFloat(f[i], 64)
		}
		return l
	}
	// darwin: sysctl vm.loadavg → "{ 0.42 0.38 0.35 }"
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return l
	}
	f := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}"))
	for i := 0; i < 3 && i < len(f); i++ {
		l[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return l
}
