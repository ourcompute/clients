//go:build !windows

package main

import "syscall"

// freeGBOn: free space on the filesystem holding path, in GB.
func freeGBOn(path string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int(uint64(st.Bavail) * uint64(st.Bsize) / 1e9)
}
