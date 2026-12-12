package unixnu

import (
	"context"
	"os"
	"syscall"
	"time"

	"clivm/internal/storage"
)

// The repository's Linux driver currently supplies the regular-copy fallback.
// Prefer FICLONE on Btrfs/XFS without changing the shared driver.
type reflinkDriver struct{ storage.Driver }

func defaultStorage() storage.Driver { return reflinkDriver{storage.NewDriver()} }

func (d reflinkDriver) CloneFile(ctx context.Context, src, dst string) (storage.CloneReport, error) {
	start := time.Now()
	r := storage.CloneReport{SourcePath: src, TargetPath: dst}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return r, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return r, err
	}
	const ficlone = 0x40049409 // linux/fs.h, arm64
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd())
	if err = out.Close(); err != nil {
		return r, err
	}
	switch errno {
	case 0:
		r.Method = storage.MethodReflink
		r.DurationMS = time.Since(start).Milliseconds()
		return r, nil
	case syscall.EOPNOTSUPP, syscall.EXDEV, syscall.ENOTTY, syscall.EINVAL, syscall.ENOSYS:
		if err := os.Remove(dst); err != nil {
			return r, err
		}
		return d.Driver.CloneFile(ctx, src, dst)
	default:
		return r, &os.LinkError{Op: "FICLONE", Old: src, New: dst, Err: errno}
	}
}
