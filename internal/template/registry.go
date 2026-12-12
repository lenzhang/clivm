package template

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func ListTemplates(rootDir string) ([]TemplateManifest, error) {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, err
	}
	var result []TemplateManifest
	for _, d := range entries {
		if !d.IsDir() || !validName(d.Name()) {
			continue
		}
		dir := filepath.Join(rootDir, d.Name())
		if _, err := os.Lstat(filepath.Join(dir, manifestFile)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		m, err := ReadManifest(dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name(), err)
		}
		if m.Name != d.Name() {
			return nil, fmt.Errorf("template name mismatch in %q", d.Name())
		}
		result = append(result, m)
	}
	return result, nil
}

type source struct {
	name string
	root *os.Root
	base *url.URL
}

var registryClient = &http.Client{
	Timeout:       2 * time.Hour,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s source) open(ctx context.Context, path string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if s.root != nil {
		f, info, err := regular(s.root, path)
		if err != nil {
			return nil, 0, err
		}
		return f, info.Size(), nil
	}
	u := *s.base
	u.Path = strings.TrimRight(u.Path, "/") + "/" + s.name + "/" + path
	u.RawPath = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	res, err := registryClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, 0, fmt.Errorf("registry GET %q: %s", path, res.Status)
	}
	return res.Body, res.ContentLength, nil
}

// publish never replaces an installed template. Active overlays may still refer to it.
func publish(ctx context.Context, dstRoot, name string, fill func(string) (TemplateManifest, error)) (TemplateManifest, error) {
	var zero TemplateManifest
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if dstRoot == "" || !validName(name) {
		return zero, errors.New("invalid destination or template name")
	}
	if err := os.MkdirAll(dstRoot, 0700); err != nil {
		return zero, err
	}
	dst := filepath.Join(dstRoot, name)
	if _, err := os.Lstat(dst); err == nil {
		return zero, fmt.Errorf("%s: %w", name, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	stage, err := os.MkdirTemp(dstRoot, ".clivm-stage-*")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(stage)
	m, err := fill(stage)
	if err != nil {
		return zero, err
	}
	if err = WriteManifest(stage, m); err != nil {
		return zero, err
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if err = os.Rename(stage, dst); err != nil {
		return zero, err
	}
	return m, nil
}

// PullTemplate trusts the registry's manifest. Use a trusted mount or HTTPS
// when authenticity matters. Files are verified by reading back staged bytes.
func PullTemplate(ctx context.Context, srcRootOrURL, name, dstRoot string) (TemplateManifest, error) {
	var zero TemplateManifest
	if !validName(name) || srcRootOrURL == "" {
		return zero, errors.New("invalid template name or registry")
	}
	s := source{name: name}
	if strings.Contains(srcRootOrURL, "://") {
		u, err := url.Parse(srcRootOrURL)
		if err != nil {
			return zero, err
		}
		switch u.Scheme {
		case "file":
			if (u.Host != "" && u.Host != "localhost") || !filepath.IsAbs(u.Path) {
				return zero, errors.New("expected local absolute file URL")
			}
			srcRootOrURL = filepath.FromSlash(u.Path)
		case "http", "https":
			if u.Host == "" {
				return zero, errors.New("missing registry host")
			}
			s.base = u
		default:
			return zero, errors.New("unsupported registry scheme")
		}
	}
	if s.base == nil {
		parent, err := os.OpenRoot(srcRootOrURL)
		if err != nil {
			return zero, err
		}
		defer parent.Close()
		s.root, err = parent.OpenRoot(name)
		if err != nil {
			return zero, err
		}
		defer s.root.Close()
	}
	m, err := s.manifest(ctx)
	if err != nil {
		return zero, err
	}
	if m.Name != name {
		return zero, errors.New("registry returned another template")
	}
	return publish(ctx, dstRoot, name, func(stage string) (TemplateManifest, error) {
		root, err := os.OpenRoot(stage)
		if err != nil {
			return zero, err
		}
		defer root.Close()
		for _, entry := range m.Files {
			if err = s.fetch(ctx, root, entry); err != nil {
				return zero, fmt.Errorf("pull %q: %w", entry.Path, err)
			}
		}
		return m, nil
	})
}

func (s source) fetch(ctx context.Context, root *os.Root, entry FileEntry) error {
	in, size, err := s.open(ctx, entry.Path)
	if err != nil {
		return err
	}
	defer in.Close()
	if size >= 0 && size != entry.Size {
		return errors.New("unexpected file size")
	}
	name := filepath.FromSlash(entry.Path)
	if err = root.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|entry.Mode&0100)
	if err != nil {
		return err
	}
	_, err = io.CopyN(out, contextReader{ctx, in}, entry.Size)
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if n, e := io.CopyN(io.Discard, in, 1); n != 0 || e != io.EOF {
		return errors.New("unexpected trailing data or incomplete transfer")
	}
	return verifyFile(ctx, root, entry)
}
