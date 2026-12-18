//go:build windows

package main

import "os/exec"

// detach: CREATE_NEW_PROCESS_GROUP would need golang.org/x/sys; the bundled
// setup.bat already starts its server detached, so a plain Start is fine.
func detach(cmd *exec.Cmd) {}
