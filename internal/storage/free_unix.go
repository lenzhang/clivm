//go:build darwin || linux

package storage

import "syscall"

// FreeBytes returns the space that is available on the file system of path.
func FreeBytes(path string) (uint64, bool) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, false
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), true
}
