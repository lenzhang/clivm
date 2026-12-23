//go:build !darwin

package vphone

import (
	"errors"
	"os/exec"
)

// Virtual iPhones do not run here: see Supported.
func ownGroup(*exec.Cmd)     {}
func hostMemory() uint64     { return 0 }
func hostBuild() string      { return "" }
func alive(int) bool         { return true }
func killChildren(int) error { return errors.ErrUnsupported }
