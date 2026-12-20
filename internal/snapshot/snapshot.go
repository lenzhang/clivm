// Package snapshot manages immutable, named disk and app snapshots.
package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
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

type Store struct {
	// ReleaseSimulator removes a local simctl clone after its last reference.
	ReleaseSimulator func(string) error
	root             string
	mu               sync.RWMutex
	hashes           hashes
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
	return s.inspect(name)
}

func (s *Store) Resolve(name string) (p.SnapshotInfo, string, error) {
	return s.ResolveContext(context.Background(), name)
}

func (s *Store) ResolveContext(ctx context.Context, name string) (p.SnapshotInfo, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := s.inspect(name)
	dir := filepath.Join(s.root, name)
	if err == nil {
		err = verify(ctx, &s.hashes, dir, info)
	}
	return info, dir, err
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

func (s *Store) stage(ctx context.Context, name string, fill func(string) (p.SnapshotInfo, error)) (p.SnapshotInfo, error) {
	var zero p.SnapshotInfo
	if name != "" {
		if err := ValidateName(name); err != nil {
			return zero, err
		}
		if err := fresh(filepath.Join(s.root, name)); err != nil {
			return zero, err
		}
	}
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return zero, err
	}
	dir, err := os.MkdirTemp(s.root, ".tmp-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(dir)
	info, err := fill(dir)
	if err != nil {
		return zero, err
	}
	if err = write(dir, info); err != nil {
		return zero, err
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	dst := filepath.Join(s.root, info.Name)
	if err = fresh(dst); err != nil {
		return zero, err
	}
	return info, os.Rename(dir, dst)
}

func (s *Store) Create(ctx context.Context, info p.SnapshotInfo, templateDir string, save func(string) (providers.SnapshotArtifact, error)) (p.SnapshotInfo, error) {
	if err := ValidateName(info.Name); err != nil {
		return p.SnapshotInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var udid string
	result, err := s.stage(ctx, info.Name, func(dir string) (p.SnapshotInfo, error) {
		a, err := save(dir)
		if a.Provider == "apple-simctl" {
			udid = a.Metadata["snapshot_udid"]
		}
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
		err = seal(ctx, &s.hashes, dir, templateDir, &info)
		return info, err
	})
	if err != nil && udid != "" && s.ReleaseSimulator != nil {
		err = errors.Join(err, s.ReleaseSimulator(udid))
	}
	return result, err
}

func copyTree(ctx context.Context, src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	driver := storage.NewDriver()
	for _, e := range entries {
		if e.Name() == manifest {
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
	defer s.mu.Unlock()
	info, err := s.inspect(src)
	if err != nil {
		return info, err
	}
	return s.stage(ctx, dst, func(dir string) (p.SnapshotInfo, error) {
		info.Name, info.ParentSnapshot, info.CreatedAt = dst, src, time.Now().UTC()
		if description != "" {
			info.Description = description
		}
		return info, copyTree(ctx, filepath.Join(s.root, src), dir)
	})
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
	defer s.mu.Unlock()
	info, err := s.inspect(name)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(filepath.Join(s.root, name))
	if err != nil {
		return err
	}
	infos, err := s.list("")
	if err != nil {
		return err
	}
	udid := info.Metadata["snapshot_udid"]
	for _, other := range infos {
		if other.Name == name {
			continue
		}
		if other.Metadata["snapshot_udid"] == udid {
			udid = ""
		}
		for _, f := range other.Files {
			if filepath.Ext(f.Path) != ".qcow2" {
				continue
			}
			backing, err := storage.QCOW2Backing(filepath.Join(s.root, other.Name, f.Path))
			if err != nil {
				return err
			}
			if backing != "" && inside(dir, backing) {
				return fmt.Errorf("%w by %s", ErrInUse, other.Name)
			}
		}
	}
	if info.Provider == "apple-simctl" && udid != "" && s.ReleaseSimulator != nil {
		if err = s.ReleaseSimulator(udid); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}
