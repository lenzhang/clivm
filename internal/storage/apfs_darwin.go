//go:build darwin && cgo

package storage

/*
#include <stdlib.h>
#include <sys/clonefile.h>
*/
import "C"

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

type apfsDriver struct{ copyDriver }

func NewDriver() Driver         { return apfsDriver{copyDriver{clone: cloneFile}} }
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
	from, to := C.CString(src), C.CString(dst)
	defer C.free(unsafe.Pointer(from))
	defer C.free(unsafe.Pointer(to))
	rc, err := C.clonefile(from, to, 0)
	if rc == 0 {
		return true, nil
	}
	switch err {
	case syscall.EXDEV, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS:
		return false, nil
	}
	return false, &os.LinkError{Op: "clonefile", Old: src, New: dst, Err: err}
}
