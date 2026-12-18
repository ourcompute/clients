//go:build windows

package main

import (
	"os/exec"
	"strconv"
	"strings"
)

// freeGBOn: free space on the filesystem holding path, in GB.
func freeGBOn(path string) int {
	if len(path) < 2 || path[1] != ':' {
		return -1
	}
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		"(Get-CimInstance Win32_LogicalDisk -Filter 'DeviceID=\""+path[:2]+"\\\"').FreeSpace").Output()
	if err != nil {
		return -1
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return int(n / 1e9)
}
