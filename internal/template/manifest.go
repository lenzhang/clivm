// Package template builds and verifies immutable disk templates and local warm state.
package template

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
	"slices"
	"strings"
	"time"

	"clivm/internal/protocol"
)

const (
	TargetLinux  protocol.TargetOS = "linux"
	TargetUniXNU protocol.TargetOS = "unixnu"
	manifestFile                   = "manifest.json"
	maxManifest                    = 8 << 20
)

type TemplateManifest struct {
	Name          string            `json:"name"`
	Target        protocol.TargetOS `json:"target"`
	Arch          string            `json:"arch"`
	OSVersion     string            `json:"os_version"`
	Provider      string            `json:"provider"`
	CreatedAt     time.Time         `json:"created_at"`
	Preauthorized bool              `json:"preauthorized"`
	SourceKind    string            `json:"source_kind,omitempty"`
	SourcePath    string            `json:"source_path,omitempty"` // relative to the bundle
	SourceSHA256  string            `json:"source_sha256,omitempty"`
	InstallDisk   *DiskPlan         `json:"install_disk,omitempty"`
	FirstBoot     string            `json:"first_boot,omitempty"`
	Helpers       map[string]string `json:"helpers,omitempty"`
	WarmSnapshot  *WarmSnapshotMeta `json:"warm_snapshot,omitempty"`
	Files         []FileEntry       `json:"files"`
}

// DiskPlan describes the target of an installation, even on hosts without
// qemu-img or a compatible Virtualization.framework hardware model.
type DiskPlan struct {
	Path          string `json:"path"`
	Format        string `json:"format"`
	SizeBytes     int64  `json:"size_bytes"`
	Sparse        bool   `json:"sparse"`
	AuxiliaryPath string `json:"auxiliary_path,omitempty"`
}

type FileEntry struct {
	Path   string      `json:"path"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
	Format string      `json:"format"`
	Mode   fs.FileMode `json:"mode,omitempty"`
}

func validPath(p string) bool {
	return fs.ValidPath(p) && p != "." && !strings.ContainsAny(p, "\\:\x00\r\n") && filepath.IsLocal(filepath.FromSlash(p))
}
func validName(n string) bool {
	return validPath(n) && !strings.HasPrefix(n, ".") && !strings.Contains(n, "/") && strings.TrimSpace(n) == n
}

func (m TemplateManifest) validate() error {
	if !validName(m.Name) || m.Target == "" || (m.Arch != "arm64" && m.Arch != "amd64") || len(m.Files) == 0 {
		return errors.New("invalid template identity, architecture or empty file list")
	}
	if m.WarmSnapshot != nil {
		if err := m.WarmSnapshot.validate(); err != nil {
			return err
		}
	}
	seen := map[string]bool{manifestFile: true}
	for _, f := range m.Files {
		if f.Format == "warm_state" && (m.WarmSnapshot == nil || !m.WarmSnapshot.contains(f.Path)) {
			return errors.New("orphaned warm state")
		}
		digest, err := hex.DecodeString(f.SHA256)
		key := strings.ToLower(f.Path)
		if !validPath(f.Path) || seen[key] || f.Size < 0 || err != nil || len(digest) != sha256.Size || f.Mode != f.Mode.Perm() {
			return fmt.Errorf("invalid or duplicate template entry %q", f.Path)
		}
		seen[key] = true
	}
	if m.SourceKind != "" {
		if !(m.SourceKind == "iso" && m.Target == protocol.TargetWindows || m.SourceKind == "ipsw" && m.Target == protocol.TargetMacOS) {
			return errors.New("installation media does not match target")
		}
		if !slices.ContainsFunc(m.Files, func(f FileEntry) bool {
			return f.Path == m.SourcePath && f.Format == m.SourceKind && f.Size > 0 && f.SHA256 == m.SourceSHA256
		}) {
			return errors.New("installation media missing or inconsistent with file list")
		}
	}
	return nil
}

// WriteManifest atomically replaces only the metadata, leaving backing files in place.
func WriteManifest(dir string, m TemplateManifest) error {
	if err := m.validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if len(b) >= maxManifest {
		return errors.New("manifest too large")
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, manifestFile))
}

func ReadManifest(dir string) (TemplateManifest, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return TemplateManifest{}, err
	}
	defer root.Close()
	src := source{root: root, name: filepath.Base(filepath.Clean(dir))}
	return src.manifest(context.Background())
}

// The original stage-nas-guest.sh bundles have hashes but no sizes or identity.
func (s source) manifest(ctx context.Context) (TemplateManifest, error) {
	var m TemplateManifest
	f, _, err := s.open(ctx, manifestFile)
	if err != nil {
		return m, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
	if err != nil {
		return m, err
	}
	if len(b) > maxManifest {
		return m, errors.New("manifest too large")
	}
	var doc struct {
		TemplateManifest
		Alpine string            `json:"alpine"`
		SHA256 map[string]string `json:"sha256"`
	}
	if err = json.Unmarshal(b, &doc); err != nil {
		return m, err
	}
	m = doc.TemplateManifest
	if m.Name == "" && doc.Alpine != "" && len(doc.SHA256) > 0 && (s.name == "hvf-guest-arm64" || s.name == "unixnu-mobile-arm64") {
		m = TemplateManifest{Name: s.name, Target: TargetLinux, Arch: "arm64", OSVersion: doc.Alpine, Provider: "qemu-hvf-linux"}
		if s.name == "unixnu-mobile-arm64" {
			m.Provider = "unixnu-virt"
		}
		for path, sum := range doc.SHA256 {
			if !validPath(path) {
				return m, fmt.Errorf("unsafe legacy path %q", path)
			}
			file, size, e := s.open(ctx, path)
			if e != nil {
				return m, e
			}
			file.Close()
			if size < 0 {
				return m, fmt.Errorf("missing legacy content length for %q", path)
			}
			m.Files = append(m.Files, FileEntry{Path: path, Size: size, SHA256: sum, Format: format(path)})
		}
		slices.SortFunc(m.Files, func(a, b FileEntry) int { return strings.Compare(a.Path, b.Path) })
	}
	return m, m.validate()
}

func format(path string) string {
	switch path {
	case "vmlinuz-virt":
		return "kernel"
	case "initramfs-clivm.cpio.gz":
		return "initramfs"
	}
	return strings.TrimPrefix(filepath.Ext(path), ".")
}

func regular(root *os.Root, path string) (*os.File, fs.FileInfo, error) {
	if !validPath(path) {
		return nil, nil, fmt.Errorf("unsafe file path %q", path)
	}
	name := filepath.FromSlash(path)
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("expected regular file %q", path)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		f.Close()
		return nil, nil, fmt.Errorf("file changed while opening %q", path)
	}
	return f, info, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func fingerprint(ctx context.Context, root *os.Root, path string) (FileEntry, error) {
	f, info, err := regular(root, path)
	if err != nil {
		return FileEntry{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx, f})
	if err != nil {
		return FileEntry{}, err
	}
	if n != info.Size() {
		return FileEntry{}, fmt.Errorf("file size changed for %q", path)
	}
	return FileEntry{Path: path, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), Format: format(path), Mode: info.Mode().Perm()}, nil
}

func verifyFile(ctx context.Context, root *os.Root, expected FileEntry) error {
	info, err := root.Lstat(filepath.FromSlash(expected.Path))
	if err != nil {
		return err
	}
	if info.Size() != expected.Size {
		return fmt.Errorf("size mismatch for %q", expected.Path)
	}
	actual, err := fingerprint(ctx, root, expected.Path)
	if err != nil {
		return err
	}
	if actual.Size != expected.Size || !strings.EqualFold(actual.SHA256, expected.SHA256) {
		return fmt.Errorf("SHA-256 mismatch for %q", expected.Path)
	}
	return nil
}

func VerifyTemplate(dir string) (TemplateManifest, error) {
	m, err := ReadManifest(dir)
	if err != nil {
		return m, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return m, err
	}
	defer root.Close()
	for _, f := range m.Files {
		if err = verifyFile(context.Background(), root, f); err != nil {
			return m, err
		}
	}
	return m, nil
}
