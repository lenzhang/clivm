package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	p "clivm/internal/protocol"
	"clivm/internal/providers/qemu"
	"clivm/internal/providers/vphone"
	"clivm/internal/storage"
)

const (
	maxBundle   = 1 << 40
	maxManifest = 32 << 20
	maxEntries  = 100000
)

func archive(path string) bool {
	return strings.HasSuffix(path, ".tar.gz") || strings.HasSuffix(path, ".tgz")
}

func pack(ctx context.Context, dir string, out io.Writer) error {
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	err := walk(dir, func(path, rel string, d fs.DirEntry) error {
		st, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(st, "")
		if err != nil {
			return err
		}
		h.Name = rel
		if err = tw.WriteHeader(h); err != nil || d.IsDir() {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, reader{ctx, f})
		return err
	})
	return errors.Join(err, tw.Close(), gz.Close())
}

func unpack(ctx context.Context, src, dir string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(reader{ctx, f})
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var size int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// Read the gzip trailer so a truncated archive cannot be published.
			if n, e := io.CopyN(io.Discard, gz, 1<<20); n == 1<<20 || e != io.EOF {
				return ErrInvalid
			}
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !local(name) || seen[name] || len(seen) >= maxEntries || h.Size < 0 || h.Size > maxBundle-size || name == manifest && h.Size > maxManifest {
			return ErrInvalid
		}
		seen[name] = true
		size += h.Size
		path := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(path, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|os.FileMode(h.Mode)&0100)
			if err != nil {
				return err
			}
			_, err = io.CopyN(out, tr, h.Size)
			if err = errors.Join(err, out.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: unsupported tar entry %q", ErrInvalid, name)
		}
	}
}

// A simulator UDID is meaningful only to the host that created it. Strip
// both references, including the provider's private restore metadata.
func portable(dir string, info *p.SnapshotInfo) error {
	delete(info.Metadata, "snapshot_udid")
	delete(info.Metadata, "memory")
	// An exported snapshot has no memory state, and QEMU must not load one
	// from elsewhere.
	if err := os.RemoveAll(filepath.Join(dir, qemu.MemoryDir)); err != nil {
		return err
	}
	info.Portable = true
	if info.Provider != "apple-simctl" {
		return nil
	}
	path := filepath.Join(dir, "ios_snapshot.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var meta map[string]json.RawMessage
	if err = json.Unmarshal(b, &meta); err != nil {
		return err
	}
	for key := range meta {
		if strings.EqualFold(key, "snapshot_udid") || strings.EqualFold(key, "SnapshotUDID") {
			delete(meta, key)
		}
	}
	b, err = json.Marshal(meta)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func (s *Store) Import(ctx context.Context, src, name string) (p.SnapshotInfo, error) {
	reserved := ""
	if name != "" {
		s.mu.Lock()
		err := s.reserveLocked(name)
		s.mu.Unlock()
		if err != nil {
			return p.SnapshotInfo{}, err
		}
		reserved = name
		defer s.unreserve(reserved)
	}
	result, tmp, err := s.build(ctx, func(dir string) (p.SnapshotInfo, error) {
		var info p.SnapshotInfo
		st, err := os.Lstat(src)
		if err != nil {
			return info, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		switch {
		case st.IsDir():
			if info, err = read(src); err == nil {
				err = verify(ctx, &s.hashes, src, info)
			}
			if err == nil {
				err = copyTree(ctx, src, dir, false)
			}
		case st.Mode().IsRegular() && archive(src):
			if err = unpack(ctx, src, dir); err == nil {
				info, err = read(dir)
			}
		default:
			err = ErrInvalid
		}
		if err != nil {
			return info, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err = verify(ctx, &s.hashes, dir, info); err != nil {
			return info, err
		}
		if name != "" {
			info.Name = name
		}
		if err = portable(dir, &info); err != nil {
			return info, err
		}
		if info.Provider == "apple-simctl" {
			err = seal(ctx, &s.hashes, dir, "", &info)
		}
		return info, err
	})
	if err != nil {
		return p.SnapshotInfo{}, err
	}
	if err = s.publish(tmp, result); err != nil {
		os.RemoveAll(tmp)
		return p.SnapshotInfo{}, err
	}
	return result, nil
}

func (s *Store) Export(ctx context.Context, name, output string, standalone bool) (p.SnapshotExportResponse, error) {
	var result p.SnapshotExportResponse
	s.mu.Lock()
	info, err := s.inspect(name)
	if err == nil {
		s.pinLocked(name)
	}
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	defer s.unpin(name)
	if info.Provider == "android-avd" {
		// The rest is its memory, which can hold secrets.
		return result, fmt.Errorf("%w: %s cannot leave this computer, as the Android emulator keeps the disk's part of it in the AVD. Export the app's APK and test data instead", ErrInvalid, name)
	}
	if info.Provider == vphone.Name {
		return result, fmt.Errorf("%w: %s cannot leave this computer, as it is a copy of the whole virtual iPhone, with Apple's software. Export the app's IPA and test data instead", ErrInvalid, name)
	}
	if output == "" {
		return result, ErrInvalid
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return result, err
	}
	if err = fresh(output); err != nil {
		return result, err
	}
	root, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return result, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return result, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return result, err
	}
	if inside(root, parent) {
		return result, fmt.Errorf("%w: destination inside snapshot store", ErrInvalid)
	}
	src := filepath.Join(s.root, name)
	if err = verify(ctx, &s.hashes, src, info); err != nil {
		return result, err
	}
	// For archive exports stage on the source filesystem, where CoW is
	// available, and stream only the compressed bytes to the destination.
	if archive(output) {
		parent = s.root
	}
	dir, err := os.MkdirTemp(parent, ".tmp-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(dir)
	if err = copyTree(ctx, src, dir, false); err != nil {
		return result, err
	}
	if err = portable(dir, &info); err != nil {
		return result, err
	}
	for _, f := range info.Files {
		path := filepath.Join(dir, f.Path)
		switch filepath.Ext(path) {
		case ".vzvmsave":
			if err = os.Remove(path); err != nil {
				return result, err
			}
		case ".qcow2":
			orig := filepath.Join(src, f.Path)
			backing, err := storage.QCOW2Backing(orig)
			if err != nil {
				return result, err
			}
			// A snapshot of a restored session may reference another snapshot.
			// Such a chain must travel with the export even in thin mode.
			if backing == "" || !standalone && !inside(root, backing) {
				continue
			}
			if err = os.Remove(path); err != nil {
				return result, err
			}
			if err = storage.ConvertQCOW2(ctx, "", orig, path); err != nil {
				return result, err
			}
			if f.Path == "disk.qcow2" {
				if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil {
					if err = qemu.WriteCheckpointManifest(dir); err != nil {
						return result, err
					}
				}
			}
		}
	}
	if err = seal(ctx, &s.hashes, dir, "", &info); err != nil {
		return result, err
	}
	if err = write(dir, info); err != nil {
		return result, err
	}
	result = p.SnapshotExportResponse{Snapshot: info, OutputPath: output, Format: "dir", Bytes: info.SizeBytes}
	if !archive(output) {
		if err = fresh(output); err != nil {
			return result, err
		}
		return result, os.Rename(dir, output)
	}
	out, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return result, err
	}
	if err = errors.Join(pack(ctx, dir, out), out.Close()); err != nil {
		os.Remove(output)
		return result, err
	}
	st, err := os.Stat(output)
	if err != nil {
		return result, err
	}
	result.Format, result.Bytes = "tar.gz", st.Size()
	return result, nil
}
