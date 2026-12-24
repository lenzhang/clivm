// Package snapshot manages immutable, named disk and app snapshots.
package snapshot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
	"clivm/internal/providers/vphone"
	"clivm/internal/storage"
)

const manifest = "snapshot.json"

var (
	ErrInvalid       = errors.New("invalid snapshot")
	ErrExists        = os.ErrExist
	ErrNotFound      = errors.New("snapshot not found")
	ErrInUse         = errors.New("snapshot in use")
	ErrSnapshotInUse = ErrInUse
	validName        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

func ResolveRoot() string {
	if dir := os.Getenv("CLIVM_SNAPSHOT_DIR"); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".clivm", "snapshots")
	}
	return filepath.Join(os.TempDir(), "clivm-snapshots")
}

func ValidateName(name string) error {
	if name == "import" || !validName.MatchString(name) {
		return fmt.Errorf("%w: name %q", ErrInvalid, name)
	}
	return nil
}

// deviceKeys has, by provider, the metadata that names the device of a
// snapshot, which the provider keeps outside the snapshot's directory.
var deviceKeys = map[string]string{"apple-simctl": "snapshot_udid", vphone.Name: vphone.SnapshotKey}

type Store struct {
	// Release has, by provider, what removes the device that belongs to a
	// snapshot, after the last snapshot that refers to it.
	Release map[string]func(device string) error
	root    string
	// mu guards metadata and the maps below, never long disk I/O. reserved
	// names are being saved, cloned or imported; pinned names have readers
	// that must finish before the snapshot can be deleted.
	mu       sync.RWMutex
	reserved map[string]bool
	pins     map[string]int
	hashes   hashes
}

func NewStore(root string) *Store { return &Store{root: root} }

func local(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00") && filepath.IsLocal(filepath.FromSlash(name))
}

func check(info p.SnapshotInfo) error {
	if ValidateName(info.Name) != nil || info.Version != 1 || info.Provider == "" || info.CreatedAt.IsZero() || info.ParentSnapshot != "" && ValidateName(info.ParentSnapshot) != nil {
		return ErrInvalid
	}
	switch info.Target {
	case p.TargetAndroid, p.TargetIOS, p.TargetMacOS, p.TargetWindows, p.TargetHarmonyOS:
	default:
		return ErrInvalid
	}
	seen := map[string]bool{}
	var size int64
	for _, f := range info.Files {
		digest, err := hex.DecodeString(f.SHA256)
		if err != nil || len(digest) != sha256.Size || !local(f.Path) || f.Path == manifest || seen[f.Path] || f.SizeBytes < 0 || f.SizeBytes > maxBundle-size || f.BackingRel != "" && !local(f.BackingRel) {
			return ErrInvalid
		}
		size += f.SizeBytes
		seen[f.Path] = true
	}
	if size != info.SizeBytes {
		return ErrInvalid
	}
	return nil
}

func read(dir string) (p.SnapshotInfo, error) {
	var info p.SnapshotInfo
	path := filepath.Join(dir, manifest)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxManifest {
		return info, fmt.Errorf("%w: missing or invalid %s", ErrInvalid, manifest)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return info, err
	}
	if json.Unmarshal(b, &info) != nil || check(info) != nil {
		return info, fmt.Errorf("%w: malformed %s", ErrInvalid, manifest)
	}
	return info, nil
}

func (s *Store) inspect(name string) (p.SnapshotInfo, error) {
	if err := ValidateName(name); err != nil {
		return p.SnapshotInfo{}, err
	}
	dir := filepath.Join(s.root, name)
	st, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return p.SnapshotInfo{}, ErrNotFound
	}
	if err != nil {
		return p.SnapshotInfo{}, err
	}
	if !st.IsDir() {
		return p.SnapshotInfo{}, ErrInvalid
	}
	info, err := read(dir)
	if err == nil && info.Name != name {
		err = ErrInvalid
	}
	return info, err
}

func (s *Store) Inspect(name string) (p.SnapshotInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := s.inspect(name)
	if err == nil {
		info.MemoryBytes = memorySize(filepath.Join(s.root, name))
	}
	return info, err
}

// memorySize is the disk space that the saved memory in a snapshot's directory
// takes. The manifest leaves it out, because it only has what can be exported.
// The disk that an iPhone's state contains does not count: it is a clone of the
// template's and shares nearly all of its blocks.
func memorySize(dir string) (n int64) {
	dir = filepath.Join(dir, qemu.MemoryDir)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if _, disk := vphone.DiskFiles[e.Name()]; disk || !e.Type().IsRegular() {
			continue
		}
		if fi, err := e.Info(); err == nil {
			n += diskSize(fi)
		}
	}
	return n
}

func (s *Store) Resolve(name string) (p.SnapshotInfo, string, error) {
	return s.ResolveContext(context.Background(), name)
}

func (s *Store) ResolveContext(ctx context.Context, name string) (p.SnapshotInfo, string, error) {
	dir := filepath.Join(s.root, name)
	s.mu.Lock()
	info, err := s.inspect(name)
	if err == nil {
		s.pinLocked(name)
	}
	s.mu.Unlock()
	if err != nil {
		return info, dir, err
	}
	defer s.unpin(name)
	err = verify(ctx, &s.hashes, dir, info)
	return info, dir, err
}

// pinLocked keeps Delete away while a reader uses a snapshot. Hold s.mu.
func (s *Store) pinLocked(name string) {
	if s.pins == nil {
		s.pins = make(map[string]int)
	}
	s.pins[name]++
}

func (s *Store) unpin(name string) {
	s.mu.Lock()
	if s.pins[name]--; s.pins[name] <= 0 {
		delete(s.pins, name)
	}
	s.mu.Unlock()
}

// reserveLocked claims a destination name while it is being built. Hold s.mu.
func (s *Store) reserveLocked(name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if s.reserved[name] {
		return fmt.Errorf("%w: %s", ErrExists, name)
	}
	if err := fresh(filepath.Join(s.root, name)); err != nil {
		return err
	}
	if s.reserved == nil {
		s.reserved = make(map[string]bool)
	}
	s.reserved[name] = true
	return nil
}

func (s *Store) unreserve(name string) {
	s.mu.Lock()
	delete(s.reserved, name)
	s.mu.Unlock()
}

func (s *Store) list(target p.TargetOS) ([]p.SnapshotInfo, error) {
	out := []p.SnapshotInfo{}
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || ValidateName(e.Name()) != nil {
			continue
		}
		info, err := s.inspect(e.Name())
		if err != nil {
			return nil, err
		}
		if target == "" || target == info.Target {
			info.MemoryBytes = memorySize(filepath.Join(s.root, e.Name()))
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Name < out[j].Name
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (s *Store) List(target p.TargetOS) ([]p.SnapshotInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.list(target)
}

type reader struct {
	ctx context.Context
	r   io.Reader
}

func (r reader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(buf)
}

func walk(dir string, visit func(string, string, fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !local(rel) || !d.IsDir() && !d.Type().IsRegular() {
			return fmt.Errorf("%w: unsafe entry %q", ErrInvalid, rel)
		}
		if rel == qemu.MemoryDir && d.IsDir() {
			// Only for this machine, and large.
			return filepath.SkipDir
		}
		return visit(path, rel, d)
	})
}

func digest(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, reader{ctx, f})
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// verify checks every file against the manifest. h may skip files it read
// before that have not changed.
func verify(ctx context.Context, h *hashes, dir string, info p.SnapshotInfo) error {
	files := map[string]p.SnapshotFile{}
	for _, f := range info.Files {
		files[f.Path] = f
	}
	err := walk(dir, func(path, rel string, d fs.DirEntry) error {
		if d.IsDir() || rel == manifest {
			return nil
		}
		f, ok := files[rel]
		if !ok {
			return fmt.Errorf("%w: unexpected file %q", ErrInvalid, rel)
		}
		sum, n, err := h.digest(ctx, path)
		if err != nil {
			return err
		}
		if sum != f.SHA256 || n != f.SizeBytes {
			return fmt.Errorf("%w: SHA-256 or size mismatch for %s", ErrInvalid, rel)
		}
		delete(files, rel)
		return nil
	})
	if err == nil && len(files) != 0 {
		return fmt.Errorf("%w: missing files", ErrInvalid)
	}
	return err
}

func Verify(dir string) error {
	info, err := read(dir)
	if err != nil {
		return err
	}
	return verify(context.Background(), nil, dir, info)
}

func seal(ctx context.Context, h *hashes, dir, template string, info *p.SnapshotInfo) error {
	previous := map[string]string{}
	for _, f := range info.Files {
		previous[f.Path] = f.BackingRel
	}
	info.Files = nil
	info.SizeBytes = 0
	if template != "" {
		abs, err := filepath.Abs(template)
		if err != nil {
			return err
		}
		template = abs
	}
	return walk(dir, func(path, rel string, d fs.DirEntry) error {
		if d.IsDir() || rel == manifest {
			return nil
		}
		sum, n, err := h.digest(ctx, path)
		if err != nil {
			return err
		}
		f := p.SnapshotFile{Path: rel, SHA256: sum, SizeBytes: n}
		if filepath.Ext(path) == ".qcow2" {
			backing, err := storage.QCOW2Backing(path)
			if err != nil {
				return err
			}
			if backing != "" {
				f.BackingRel = previous[rel]
				if r, err := filepath.Rel(template, backing); template != "" && err == nil && filepath.IsLocal(r) {
					f.BackingRel = filepath.ToSlash(r)
				}
			}
		}
		info.Files = append(info.Files, f)
		info.SizeBytes += n
		return nil
	})
}

const templateStampKey = "template_stamp"

// templateStamp describes the images in templateDir that the snapshot's disks
// need. It returns "" if it needs none or they are missing.
func templateStamp(info p.SnapshotInfo, templateDir string) string {
	if templateDir == "" {
		return ""
	}
	h := sha256.New()
	found := false
	for _, f := range info.Files {
		if f.BackingRel == "" {
			continue
		}
		st, err := os.Stat(filepath.Join(templateDir, filepath.FromSlash(f.BackingRel)))
		if err != nil {
			return ""
		}
		fmt.Fprintf(h, "%s\x00%d\x00%d\x00", f.BackingRel, st.Size(), st.ModTime().UnixNano())
		found = true
	}
	if !found {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// FitsTemplate reports whether templateDir still has the images from which
// the snapshot was made, unchanged.
func FitsTemplate(info p.SnapshotInfo, templateDir string) bool {
	stamp := info.Metadata[templateStampKey]
	return stamp != "" && stamp == templateStamp(info, templateDir)
}

func write(dir string, info p.SnapshotInfo) error {
	if err := check(info); err != nil {
		return err
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > maxManifest {
		return ErrInvalid
	}
	path := filepath.Join(dir, manifest)
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func fresh(path string) error {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", ErrExists, path)
}

// build fills and seals a staging directory without holding the store lock.
// The caller publishes it with publish and removes tmp if publishing fails.
func (s *Store) build(ctx context.Context, fill func(string) (p.SnapshotInfo, error)) (p.SnapshotInfo, string, error) {
	var zero p.SnapshotInfo
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return zero, "", err
	}
	dir, err := os.MkdirTemp(s.root, ".tmp-")
	if err != nil {
		return zero, "", err
	}
	info, err := fill(dir)
	if err != nil {
		os.RemoveAll(dir)
		return zero, "", err
	}
	if err = write(dir, info); err != nil {
		os.RemoveAll(dir)
		return zero, "", err
	}
	if err = ctx.Err(); err != nil {
		os.RemoveAll(dir)
		return zero, "", err
	}
	info.MemoryBytes = memorySize(dir)
	return info, dir, nil
}

// publish renames a built staging directory into place. Check and rename are
// atomic under the lock; a reserved name still fails if something else
// published it.
func (s *Store) publish(tmp string, info p.SnapshotInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	dst := filepath.Join(s.root, info.Name)
	if err := fresh(dst); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func (s *Store) Create(ctx context.Context, info p.SnapshotInfo, templateDir string, save func(string) (providers.SnapshotArtifact, error)) (p.SnapshotInfo, error) {
	if err := ValidateName(info.Name); err != nil {
		return p.SnapshotInfo{}, err
	}
	s.mu.Lock()
	if err := s.reserveLocked(info.Name); err != nil {
		s.mu.Unlock()
		return p.SnapshotInfo{}, err
	}
	s.mu.Unlock()
	defer s.unreserve(info.Name)

	var device, provider string
	result, tmp, err := s.build(ctx, func(dir string) (p.SnapshotInfo, error) {
		a, err := save(dir)
		device, provider = a.Metadata[deviceKeys[a.Provider]], a.Provider
		if err != nil {
			return info, err
		}
		info.Version, info.CreatedAt = 1, time.Now().UTC()
		if info.Provider == "" {
			info.Provider = a.Provider
		}
		if info.Target == "" {
			info.Target = a.Target
		}
		if a.Arch != "" {
			info.Arch = a.Arch
		}
		info.Metadata, info.Portable = a.Metadata, a.Portable
		if err = seal(ctx, &s.hashes, dir, templateDir, &info); err != nil {
			return info, err
		}
		if stamp := templateStamp(info, templateDir); stamp != "" {
			info.Metadata = maps.Clone(info.Metadata)
			if info.Metadata == nil {
				info.Metadata = map[string]string{}
			}
			info.Metadata[templateStampKey] = stamp
		}
		return info, nil
	})
	if err == nil {
		err = s.publish(tmp, result)
		os.RemoveAll(tmp)
	}
	if release := s.Release[provider]; err != nil && device != "" && release != nil {
		err = errors.Join(err, release(device))
	}
	if err != nil {
		return p.SnapshotInfo{}, err
	}
	return result, nil
}

// copyTree leaves out the memory state unless the copy stays in this store.
func copyTree(ctx context.Context, src, dst string, memory bool) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	driver := storage.NewDriver()
	for _, e := range entries {
		if e.Name() == manifest || e.Name() == qemu.MemoryDir && !memory {
			continue
		}
		clone := driver.CloneFile
		if e.IsDir() {
			clone = driver.CloneDir
		}
		if _, err = clone(ctx, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Clone(ctx context.Context, src, dst, description string) (p.SnapshotInfo, error) {
	if err := ValidateName(dst); err != nil {
		return p.SnapshotInfo{}, err
	}
	s.mu.Lock()
	if err := s.reserveLocked(dst); err != nil {
		s.mu.Unlock()
		return p.SnapshotInfo{}, err
	}
	info, err := s.inspect(src)
	if err == nil {
		s.pinLocked(src)
	}
	s.mu.Unlock()
	if err != nil {
		s.unreserve(dst)
		return info, err
	}
	defer s.unreserve(dst)
	defer s.unpin(src)
	result, tmp, err := s.build(ctx, func(dir string) (p.SnapshotInfo, error) {
		info.Name, info.ParentSnapshot, info.CreatedAt = dst, src, time.Now().UTC()
		if description != "" {
			info.Description = description
		}
		return info, copyTree(ctx, filepath.Join(s.root, src), dir, true)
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

func inside(dir, path string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

func (s *Store) Delete(name string) error {
	s.mu.Lock()
	info, err := s.inspect(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if s.pins[name] > 0 {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s is being read", ErrInUse, name)
	}
	dir, err := filepath.Abs(filepath.Join(s.root, name))
	if err != nil {
		s.mu.Unlock()
		return err
	}
	infos, err := s.list("")
	if err != nil {
		s.mu.Unlock()
		return err
	}
	key := deviceKeys[info.Provider]
	device := info.Metadata[key]
	for _, other := range infos {
		if other.Name == name {
			continue
		}
		if other.Metadata[key] == device {
			device = ""
		}
		for _, f := range other.Files {
			if filepath.Ext(f.Path) != ".qcow2" {
				continue
			}
			backing, err := storage.QCOW2Backing(filepath.Join(s.root, other.Name, f.Path))
			if err != nil {
				s.mu.Unlock()
				return err
			}
			if backing != "" && inside(dir, backing) {
				s.mu.Unlock()
				return fmt.Errorf("%w by %s", ErrInUse, other.Name)
			}
		}
	}
	if release := s.Release[info.Provider]; device != "" && release != nil {
		if err = release(device); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	// Hide the directory under an invalid name before removing it, so the
	// name is free and listing does not walk a half-deleted tree.
	trash := filepath.Join(s.root, ".deleting-"+name+"-"+rand.Text())
	if err = os.Rename(dir, trash); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	return os.RemoveAll(trash)
}
