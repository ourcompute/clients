//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detach: new session so strata outlives the client's shell.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
