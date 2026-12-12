//go:build !unix

package client

import "os/exec"

func detach(*exec.Cmd) {}
