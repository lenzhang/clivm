//go:build unix

package storage

import (
	"os"
	"syscall"
)

// SameFilesystem returns false if either device cannot be determined.
func SameFilesystem(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	if err != nil {
		return false
	}
	return x.Sys().(*syscall.Stat_t).Dev == y.Sys().(*syscall.Stat_t).Dev
}
