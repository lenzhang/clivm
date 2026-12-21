//go:build linux

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	btrfsMagic = 0x9123683e
	xfsMagic   = 0x58465342
)

// NewDriver clones files with FICLONE on filesystems that support reflinks
// and falls back to a regular copy elsewhere. Directories are recreated and
// each regular file inside them is offered to FICLONE.
func NewDriver() Driver {
	return reflinkDriver{copyDriver{clone: cloneFileReflink, method: MethodReflink, entryClone: true}}
}

type reflinkDriver struct{ copyDriver }

func (reflinkDriver) Name() string { return "reflink" }

func (reflinkDriver) SupportsCoW(path string) bool {
	var fs syscall.Statfs_t
	for {
		err := syscall.Statfs(path, &fs)
		if !errors.Is(err, syscall.ENOENT) {
			return err == nil && (fs.Type == btrfsMagic || fs.Type == xfsMagic)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func cloneFileReflink(src, dst string) (bool, error) {
	info, err := os.Lstat(src)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		// Directories are copied entry by entry so each file can reflink.
		return false, nil
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	ioerr := unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	closeErr := out.Close()
	if ioerr == nil {
		if closeErr != nil {
			os.Remove(dst)
			return false, closeErr
		}
		if err = os.Chmod(dst, info.Mode().Perm()); err != nil {
			os.Remove(dst)
			return false, err
		}
		return true, nil
	}
	os.Remove(dst)
	switch {
	case errors.Is(ioerr, syscall.EOPNOTSUPP), errors.Is(ioerr, syscall.EXDEV),
		errors.Is(ioerr, syscall.ENOTTY), errors.Is(ioerr, syscall.EINVAL),
		errors.Is(ioerr, syscall.ENOSYS):
		return false, nil
	}
	return false, &os.LinkError{Op: "FICLONE", Old: src, New: dst, Err: ioerr}
}
