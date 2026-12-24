//go:build darwin || linux

package snapshot

import (
	"os"
	"syscall"
)

// diskSize leaves out the holes of a sparse file.
func diskSize(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return fi.Size()
}
