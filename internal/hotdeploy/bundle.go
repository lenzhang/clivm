// Package hotdeploy compares build artifacts and applies incremental updates
// to a stopped app. The caller owns the deployment lock for the installed app.
package hotdeploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type BundleFile struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
	Link   string      `json:"link,omitempty"`
}

type BundleManifest struct {
	Files     []BundleFile `json:"files"`
	Dirs      []string     `json:"dirs"`
	BuildHash string       `json:"build_hash"`
	Size      int64        `json:"size"`
}

type BundleDiff struct {
	Source      BundleManifest `json:"source"`
	Updated     []BundleFile   `json:"updated"`
	Deleted     []string       `json:"deleted"`
	AddedDirs   []string       `json:"added_dirs"`
	DeletedDirs []string       `json:"deleted_dirs"`
}

type cancelReader struct {
	ctx context.Context
	r   io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func digest(ctx context.Context, f *os.File) (string, int64, error) {
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, cancelReader{ctx, f})
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// ComputeArtifactHash hashes a regular file directly. Directory hashes include
// sorted names, permissions, file digests and relative framework links.
func ComputeArtifactHash(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if info.IsDir() {
		m, err := scan(context.Background(), path)
		return m.BuildHash, m.Size, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("expected file or bundle")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	return digest(context.Background(), f)
}

func scan(ctx context.Context, dir string) (BundleManifest, error) {
	var m BundleManifest
	info, err := os.Lstat(dir)
	if err != nil {
		return m, err
	}
	if !info.IsDir() {
		return m, fmt.Errorf("expected real bundle directory %q", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return m, err
	}
	defer root.Close()
	h := sha256.New()
	// WalkDir uses lexical order and does not descend through framework links.
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if !fs.ValidPath(path) || strings.Contains(path, `\`) {
			return fmt.Errorf("unsafe bundle entry %q", path)
		}
		if d.IsDir() {
			m.Dirs = append(m.Dirs, path)
			fmt.Fprintf(h, "d%s\x00", path)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name := filepath.FromSlash(path)
		file := BundleFile{Path: path, Mode: info.Mode(), Size: info.Size()}
		switch {
		case file.Mode.IsRegular():
			f, e := root.Open(name)
			if e != nil {
				return e
			}
			file.SHA256, file.Size, err = digest(ctx, f)
			if err != nil {
				return err
			}
			if file.Size != info.Size() {
				return fmt.Errorf("bundle changed during scan: %s", path)
			}
			m.Size += file.Size
		case file.Mode&fs.ModeSymlink != 0:
			// Resolve the entire chain inside the root, including any ".." targets.
			if _, err = root.Stat(name); err != nil {
				return fmt.Errorf("invalid framework link %s: %w", path, err)
			}
			file.Link, err = root.Readlink(name)
			if err != nil {
				return err
			}
			if filepath.IsAbs(file.Link) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), file.Link)) {
				return fmt.Errorf("external link %q", path)
			}
			file.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(file.Link)))
			file.Size = int64(len(file.Link))
		default:
			return fmt.Errorf("unsupported bundle entry %s", path)
		}
		fmt.Fprintf(h, "f%s\x00%o:%d:%s\n", path, file.Mode, file.Size, file.SHA256)
		m.Files = append(m.Files, file)
		return nil
	})
	if err != nil {
		return BundleManifest{}, err
	}
	m.BuildHash = hex.EncodeToString(h.Sum(nil))
	return m, nil
}

func DiffDirs(srcDir, dstDir string) (BundleDiff, error) {
	return diff(context.Background(), srcDir, dstDir)
}

func diff(ctx context.Context, srcDir, dstDir string) (BundleDiff, error) {
	var delta BundleDiff
	src, err := scan(ctx, srcDir)
	if err != nil {
		return delta, err
	}
	delta.Source = src
	var dst BundleManifest
	if _, err = os.Lstat(dstDir); err == nil {
		dst, err = scan(ctx, dstDir)
		if err != nil {
			return BundleDiff{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return BundleDiff{}, err
	}
	old := make(map[string]BundleFile, len(dst.Files))
	for _, f := range dst.Files {
		old[f.Path] = f
	}
	for _, f := range src.Files {
		if old[f.Path] != f {
			delta.Updated = append(delta.Updated, f)
		}
		delete(old, f.Path)
	}
	for _, f := range dst.Files {
		if _, ok := old[f.Path]; ok {
			delta.Deleted = append(delta.Deleted, f.Path)
		}
	}
	dirs := make(map[string]bool, len(dst.Dirs))
	for _, d := range dst.Dirs {
		dirs[d] = true
	}
	for _, d := range src.Dirs {
		if !dirs[d] {
			delta.AddedDirs = append(delta.AddedDirs, d)
		}
		delete(dirs, d)
	}
	for i := len(dst.Dirs) - 1; i >= 0; i-- {
		if d := dst.Dirs[i]; dirs[d] {
			delta.DeletedDirs = append(delta.DeletedDirs, d)
		}
	}
	return delta, nil
}
