package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type copyDriver struct {
	clone func(src, dst string) (bool, error)
}

func (copyDriver) Name() string            { return string(MethodRegularCopy) }
func (copyDriver) SupportsCoW(string) bool { return false }
func (d copyDriver) CloneFile(ctx context.Context, src, dst string) (CloneReport, error) {
	return d.fork(ctx, src, dst, false)
}
func (d copyDriver) CloneDir(ctx context.Context, src, dst string) (CloneReport, error) {
	return d.fork(ctx, src, dst, true)
}
func (d copyDriver) fork(ctx context.Context, src, dst string, dir bool) (report CloneReport, err error) {
	start := time.Now()
	report = CloneReport{SourcePath: src, TargetPath: dst}
	defer func() { report.DurationMS = time.Since(start).Milliseconds() }()
	if err = ctx.Err(); err != nil {
		return
	}
	info, err := os.Lstat(src)
	if err != nil {
		return
	}
	if info.IsDir() != dir || (!dir && !info.Mode().IsRegular()) {
		return report, fmt.Errorf("invalid clone source %q", src)
	}
	if _, err = os.Lstat(dst); err == nil {
		return report, os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	if dir {
		// Resolve aliases too, so a recursive copy cannot encounter its own output.
		parent, e := filepath.EvalSymlinks(filepath.Dir(dst))
		if e != nil {
			return report, e
		}
		parent, e = filepath.Abs(parent)
		if e != nil {
			return report, e
		}
		for {
			p, e := os.Stat(parent)
			if e != nil {
				return report, e
			}
			if os.SameFile(info, p) {
				return report, errors.New("destination inside source")
			}
			if parent == filepath.Dir(parent) {
				break
			}
			parent = filepath.Dir(parent)
		}
	}
	if d.clone != nil {
		ok, e := d.clone(src, dst)
		if e != nil {
			return report, e
		}
		if ok {
			report.Method = MethodAPFSClone
			return report, nil
		}
	}
	report.Method = MethodRegularCopy
	return report, copyEntry(ctx, src, dst, info)
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func copyEntry(ctx context.Context, src, dst string, info os.FileInfo) (err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	mode := info.Mode()
	switch {
	case mode.IsDir():
		if err = os.Mkdir(dst, 0700); err != nil {
			return
		}
		defer func() {
			if err != nil {
				os.RemoveAll(dst)
			}
		}()
		entries, e := os.ReadDir(src)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			child, e := entry.Info()
			if e != nil {
				return e
			}
			if err = copyEntry(ctx, filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name()), child); err != nil {
				return
			}
		}
		return os.Chmod(dst, mode.Perm())
	case mode.IsRegular():
		in, e := os.Open(src)
		if e != nil {
			return e
		}
		defer in.Close()
		out, e := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		defer func() {
			if e := out.Close(); err == nil {
				err = e
			}
			if err != nil {
				os.Remove(dst)
			}
		}()
		if _, err = io.Copy(out, cancelReader{ctx, in}); err != nil {
			return
		}
		return out.Chmod(mode.Perm())
	case mode&os.ModeSymlink != 0:
		target, e := os.Readlink(src)
		if e != nil {
			return e
		}
		return os.Symlink(target, dst)
	default:
		return fmt.Errorf("unsupported file type %q", src)
	}
}
