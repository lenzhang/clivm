package template

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	WarmVZ      = "vzvmsave"
	WarmQEMU    = "qemu_savevm"
	WarmAndroid = "android_quickboot"
)

type WarmSnapshotMeta struct {
	Kind string `json:"kind"`
	// RelativePath holds the savevm tag for QEMU, otherwise a file or QuickBoot directory.
	RelativePath string    `json:"relative_path"`
	CapturedAt   time.Time `json:"captured_at"`
	EstRestoreMS int64     `json:"est_restore_ms"`
}

type BootPlan struct {
	Manifest       TemplateManifest  `json:"manifest"`
	Warm           bool              `json:"warm"`
	Snapshot       *WarmSnapshotMeta `json:"snapshot,omitempty"`
	FallbackReason string            `json:"fallback_reason,omitempty"`
}

func (s WarmSnapshotMeta) validate() error {
	if !validPath(s.RelativePath) || s.EstRestoreMS < 0 || strings.EqualFold(s.RelativePath, manifestFile) {
		return errors.New("invalid snapshot path or estimate")
	}
	switch s.Kind {
	case WarmVZ, WarmAndroid:
	case WarmQEMU:
		if !validName(s.RelativePath) {
			return errors.New("invalid savevm tag")
		}
	default:
		return fmt.Errorf("unsupported snapshot kind %q", s.Kind)
	}
	return nil
}

func (s WarmSnapshotMeta) contains(p string) bool {
	return s.Kind != WarmQEMU && (p == s.RelativePath || (s.Kind == WarmAndroid && strings.HasPrefix(p, s.RelativePath+"/")))
}

// A disk-only snapshot does not qualify as a RAM checkpoint.
func checkTag(dir string, files []FileEntry, tag string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i, f := range files {
		if f.Format != "qcow2" || strings.Contains(f.Path, "/") {
			continue
		}
		disk, err := filepath.Abs(filepath.Join(dir, f.Path))
		if err != nil {
			return -1, err
		}
		info, err := os.Lstat(disk)
		if err != nil || !info.Mode().IsRegular() {
			return -1, errors.New("invalid snapshot disk")
		}
		b, err := exec.CommandContext(ctx, "qemu-img", "info", "-f", "qcow2", "--output=json", disk).Output()
		if err != nil {
			return -1, fmt.Errorf("inspect savevm: %w", err)
		}
		var data struct {
			Snapshots []struct {
				Name string `json:"name"`
				RAM  int64  `json:"vm-state-size"`
			} `json:"snapshots"`
		}
		if err = json.Unmarshal(b, &data); err != nil {
			return -1, err
		}
		for _, snap := range data.Snapshots {
			if snap.Name == tag && snap.RAM > 0 {
				return i, nil
			}
		}
	}
	return -1, errors.New("savevm RAM tag unavailable")
}

func snapshotFiles(root *os.Root, s WarmSnapshotMeta) ([]FileEntry, error) {
	var files []FileEntry
	var nonempty bool
	err := fs.WalkDir(root.FS(), s.RelativePath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if s.Kind != WarmAndroid {
				return errors.New("expected machine state file")
			}
			return nil
		}
		f, err := fingerprint(context.Background(), root, path)
		if err != nil {
			return err
		}
		nonempty = nonempty || f.Size > 0
		f.Format = "warm_state"
		files = append(files, f)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !nonempty {
		return nil, errors.New("empty snapshot")
	}
	return files, nil
}

// RecordWarmSnapshot is called with a quiescent local template after the
// provider finishes saving. Providers serialize saves with disk updates.
func RecordWarmSnapshot(templateDir string, snap WarmSnapshotMeta) (TemplateManifest, error) {
	m, err := ReadManifest(templateDir)
	if err != nil {
		return m, err
	}
	if err = snap.validate(); err != nil {
		return m, err
	}
	root, err := os.OpenRoot(templateDir)
	if err != nil {
		return m, err
	}
	defer root.Close()
	m.Files = slices.DeleteFunc(m.Files, func(f FileEntry) bool { return f.Format == "warm_state" })
	if snap.Kind == WarmQEMU {
		i, e := checkTag(templateDir, m.Files, snap.RelativePath)
		if e != nil {
			return m, e
		}
		f, e := fingerprint(context.Background(), root, m.Files[i].Path)
		if e != nil {
			return m, e
		}
		f.Format = "qcow2"
		m.Files[i] = f
	} else {
		files, e := snapshotFiles(root, snap)
		if e != nil {
			return m, e
		}
		m.Files = append(m.Files, files...)
	}
	if snap.CapturedAt.IsZero() {
		snap.CapturedAt = time.Now().UTC()
	}
	m.WarmSnapshot = &snap
	return m, WriteManifest(templateDir, m)
}

// ResolveBootPlan verifies required files even on cold starts. A damaged
// optional RAM checkpoint is recoverable. Providers still check compatibility.
func ResolveBootPlan(templateDir string, preferWarm bool) (BootPlan, error) {
	m, err := ReadManifest(templateDir)
	if err != nil {
		return BootPlan{}, err
	}
	root, err := os.OpenRoot(templateDir)
	if err != nil {
		return BootPlan{}, err
	}
	defer root.Close()
	plan := BootPlan{Manifest: m}
	var state []FileEntry
	for _, f := range m.Files {
		if f.Format == "warm_state" {
			state = append(state, f)
			continue
		}
		if err = verifyFile(context.Background(), root, f); err != nil {
			return BootPlan{}, err
		}
	}
	s := m.WarmSnapshot
	if !preferWarm || s == nil {
		return plan, nil
	}
	if s.Kind == WarmQEMU {
		_, err = checkTag(templateDir, m.Files, s.RelativePath)
	} else {
		var actual []FileEntry
		actual, err = snapshotFiles(root, *s)
		if err == nil && !slices.EqualFunc(state, actual, func(a, b FileEntry) bool {
			return a.Path == b.Path && a.Size == b.Size && strings.EqualFold(a.SHA256, b.SHA256)
		}) {
			err = errors.New("warm snapshot checksum or file list changed")
		}
	}
	if err != nil {
		plan.FallbackReason = err.Error()
		return plan, nil
	}
	plan.Warm = true
	plan.Snapshot = s
	return plan, nil
}
