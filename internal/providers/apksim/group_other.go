//go:build !unix

package apksim

import "os/exec"

// apksim does not run here: see Supported.
func ownGroup(*exec.Cmd) {}

func signalGroup(cmd *exec.Cmd, _ bool) { cmd.Process.Kill() }
