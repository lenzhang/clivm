//go:build !unix

package bootstrap

import "os/exec"

func configureProcessGroup(cmd *exec.Cmd) {}
