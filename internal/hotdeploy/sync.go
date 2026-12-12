package hotdeploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"clivm/internal/storage"
)

type SyncReport struct {
	TotalFiles       int    `json:"total_files"`
	UpdatedFiles     int    `json:"updated_files"`
	DeletedFiles     int    `json:"deleted_files"`
	SkippedFiles     int    `json:"skipped_files"`
	BytesTransferred int64  `json:"bytes_transferred"`
	BuildHash        string `json:"build_hash"`
	DurationMS       int64  `json:"duration_ms"`
	Unchanged        bool   `json:"unchanged"`
}

// Check inode ancestry too, so aliases and a destination that does not yet
// exist cannot turn stale-file deletion into removal of the source.
func checkRoots(src, dst string) error {
	for _, dir := range []string{src, dst} {
		if dir == "" {
			return errors.New("empty bundle path")
		}
		for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
			if part == ".." {
				return errors.New("parent traversal in bundle path")
			}
		}
		if filepath.Dir(dir) == filepath.Clean(dir) {
			return errors.New("invalid bundle root")
		}
	}
	src, dst = filepath.Clean(src), filepath.Clean(dst)
	source, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !source.IsDir() {
		return errors.New("source is not a real directory")
	}
	target, err := os.Lstat(dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if target != nil && !target.IsDir() {
		return errors.New("destination is not a real directory")
	}
	if err = checkAncestor(source, dst); err != nil {
		return err
	}
	if target != nil {
		return checkAncestor(target, src)
	}
	return nil
}

func checkAncestor(ancestor os.FileInfo, dir string) error {
	path, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			path = resolved
			break
		}
		if !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
			return err
		}
		path = filepath.Dir(path)
	}
	for {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if os.SameFile(ancestor, info) {
			return errors.New("bundle directories overlap")
		}
		if path == filepath.Dir(path) {
			return nil
		}
		path = filepath.Dir(path)
	}
}

// SyncAppBundle stages all changed files before modifying installed resources.
// Each file replacement is atomic. Keep the app stopped until sync succeeds.
func SyncAppBundle(ctx context.Context, srcBundle, installedBundle string) (r SyncReport, err error) {
	start := time.Now()
	defer func() { r.DurationMS = time.Since(start).Milliseconds() }()
	if err = ctx.Err(); err != nil {
		return r, err
	}
	if err = checkRoots(srcBundle, installedBundle); err != nil {
		return r, err
	}
	delta, err := diff(ctx, srcBundle, installedBundle)
	if err != nil {
		return r, err
	}
	r.BuildHash = delta.Source.BuildHash
	r.TotalFiles = len(delta.Source.Files)
	r.SkippedFiles = r.TotalFiles - len(delta.Updated)
	if err = ctx.Err(); err != nil {
		return r, err
	}
	if len(delta.Updated)+len(delta.Deleted)+len(delta.AddedDirs)+len(delta.DeletedDirs) == 0 {
		if _, err = os.Lstat(installedBundle); err == nil {
			r.Unchanged = true
			return r, nil
		}
	}
	if err = os.MkdirAll(installedBundle, 0755); err != nil {
		return r, err
	}
	root, err := os.OpenRoot(installedBundle)
	if err != nil {
		return r, err
	}
	defer root.Close()
	stage, err := os.MkdirTemp(installedBundle, ".clivm-sync-*")
	if err != nil {
		return r, err
	}
	defer root.RemoveAll(filepath.Base(stage))
	driver := storage.NewDriver()
	for i, f := range delta.Updated {
		if err = ctx.Err(); err != nil {
			return r, err
		}
		tmp := filepath.Join(stage, strconv.Itoa(i))
		if f.Link != "" {
			if err = os.Symlink(f.Link, tmp); err != nil {
				return r, err
			}
			continue
		}
		src := filepath.Join(srcBundle, filepath.FromSlash(f.Path))
		if _, err = driver.CloneFile(ctx, src, tmp); err != nil {
			return r, err
		}
		file, e := os.Open(tmp)
		if e != nil {
			return r, e
		}
		hash, size, e := digest(ctx, file)
		if e != nil {
			return r, e
		}
		if hash != f.SHA256 || size != f.Size {
			return r, fmt.Errorf("source changed during deployment: %q", f.Path)
		}
		if err = os.Chmod(tmp, f.Mode.Perm()); err != nil {
			return r, err
		}
	}
	if err = ctx.Err(); err != nil {
		return r, err
	}
	// Remove stale leaves first to handle file <-> directory transitions.
	for _, name := range delta.Deleted {
		if err = root.Remove(filepath.FromSlash(name)); err != nil {
			return r, err
		}
		r.DeletedFiles++
	}
	for _, name := range delta.DeletedDirs {
		if err = root.Remove(filepath.FromSlash(name)); err != nil {
			return r, err
		}
	}
	for _, name := range delta.AddedDirs {
		if err = root.Mkdir(filepath.FromSlash(name), 0755); err != nil {
			return r, err
		}
	}
	for i, f := range delta.Updated {
		tmp := filepath.Join(filepath.Base(stage), strconv.Itoa(i))
		if err = root.Rename(tmp, filepath.FromSlash(f.Path)); err != nil {
			return r, err
		}
		r.UpdatedFiles++
		if f.Link == "" {
			r.BytesTransferred += f.Size
		}
	}
	return r, nil
}
