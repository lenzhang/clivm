package storage

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

type apfsDriver struct{ copyDriver }

// NewDriver clones with clonefile(2). It needs no cgo, so release builds,
// which are made with CGO_ENABLED=0, get APFS clones too.
func NewDriver() Driver         { return apfsDriver{copyDriver{clone: cloneFile, method: MethodAPFSClone}} }
func (apfsDriver) Name() string { return "apfs" }
func (apfsDriver) SupportsCoW(path string) bool {
	var fs syscall.Statfs_t
	for {
		err := syscall.Statfs(path, &fs)
		if !errors.Is(err, syscall.ENOENT) {
			return err == nil && fs.Fstypename == [16]int8{'a', 'p', 'f', 's'}
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func cloneFile(src, dst string) (bool, error) {
	// Paths have already been validated by os.Lstat.
	err := unix.Clonefile(src, dst, 0)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.EXDEV), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOSYS):
		return false, nil
	}
	return false, &os.LinkError{Op: "clonefile", Old: src, New: dst, Err: err}
}
