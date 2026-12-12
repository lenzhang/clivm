// Package evidence stores private session artifacts and summarizes crash reports.
package evidence

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"unicode/utf8"

	"clivm/internal/protocol"
	"clivm/internal/storage"
)

const DefaultQuota int64 = 32 << 20

type Store struct {
	ArchiveDir string // optional, set before using the store
	root       string
	quota      int64
	mu         sync.Mutex
}

type Metadata struct {
	Identity      protocol.IdentityTuple `json:"identity"`
	Ref           string                 `json:"ref,omitempty"`
	OriginalBytes int64                  `json:"original_bytes"`
	StoredBytes   int64                  `json:"stored_bytes"`
	Truncated     bool                   `json:"truncated"`
}

// New expects one Store per private root. Quotas count stored bytes after
// redaction, including artifacts from earlier daemon runs.
func New(root string, quota int64) (*Store, error) {
	if quota < 0 {
		return nil, errors.New("negative evidence quota")
	}
	if quota == 0 {
		quota = DefaultQuota
	}
	path, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	return &Store{root: path, quota: quota, ArchiveDir: storage.ResolveTierConfig().ArchiveRoot}, nil
}

var (
	validID = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,127}$`)
	bearer  = regexp.MustCompile(`(?i)\bbearer[ \t]+[^\s,;"'&]+`)
	secret  = regexp.MustCompile(`(?i)(\b(?:token|password)\b["']?\s*[:=]\s*)("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s&;,}]+)`)
)

func Redact(data []byte) []byte {
	data = bearer.ReplaceAll(data, []byte("Bearer ***"))
	return secret.ReplaceAllFunc(data, func(m []byte) []byte {
		groups := secret.FindSubmatch(m)
		value := []byte("***")
		if bytes.HasPrefix(groups[2], []byte(`"`)) {
			value = []byte(`"***"`)
		}
		if bytes.HasPrefix(groups[2], []byte("'")) {
			value = []byte("'***'")
		}
		return append(bytes.Clone(groups[1]), value...)
	})
}

func (s *Store) session(id string) (string, error) {
	if !validID.MatchString(id) || !filepath.IsLocal(id) {
		return "", fmt.Errorf("invalid evidence session %q", id)
	}
	return filepath.Join(s.root, id), nil
}

// Put writes one artifact. When exhausted it returns truncated metadata
// with no reference instead of accumulating empty files.
func (s *Store) Put(identity protocol.IdentityTuple, data []byte) (Metadata, error) {
	m := Metadata{Identity: identity, OriginalBytes: int64(len(data))}
	dir, err := s.session(identity.SessionID)
	if err != nil {
		return m, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return m, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return m, err
	}
	if !info.IsDir() {
		return m, errors.New("expected a private session directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return m, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m, err
	}
	remaining := s.quota
	for _, entry := range entries {
		st, err := entry.Info()
		if err != nil {
			return m, err
		}
		if !st.Mode().IsRegular() {
			return m, fmt.Errorf("unexpected evidence entry %q", entry.Name())
		}
		remaining -= st.Size()
	}
	if remaining <= 0 {
		m.Truncated = len(data) > 0
		return m, nil
	}
	data = Redact(data)
	if int64(len(data)) > remaining {
		m.Truncated = true
		if utf8.Valid(data) {
			for remaining > 0 && !utf8.RuneStart(data[remaining]) {
				remaining--
			}
		}
		data = data[:remaining]
	}
	if len(data) == 0 {
		return m, nil
	}
	name := rand.Text() + ".evidence"
	path := filepath.Join(dir, name)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return m, err
	}
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		os.Remove(path)
		return m, err
	}
	m.Ref = identity.SessionID + "/" + name
	m.StoredBytes = int64(len(data))
	return m, nil
}

func (s *Store) Cleanup(id string) error {
	dir, err := s.session(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.RemoveAll(dir)
}

// ArchivePack publishes a completed pack under its original directory name.
// Staging on the archive filesystem keeps partial copies out of view. The
// caller retains ownership of the original and decides when to clean it up.
func (s *Store) ArchivePack(ctx context.Context, packDir string) error {
	if s.ArchiveDir == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if packDir == "" {
		return errors.New("missing evidence pack")
	}
	src, err := filepath.Abs(packDir)
	if err != nil {
		return err
	}
	if filepath.Dir(src) == src {
		return errors.New("invalid evidence pack root")
	}
	dst := filepath.Join(s.ArchiveDir, filepath.Base(src))
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return os.ErrExist
		}
		return err
	}
	if err := os.MkdirAll(s.ArchiveDir, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(s.ArchiveDir, ".archive-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tmp := filepath.Join(stage, "pack")
	if _, err := storage.NewDriver().CloneDir(ctx, src, tmp); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
