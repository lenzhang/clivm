package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxExpanded = 512 << 20

func extract(stage string, data []byte, goos string) ([]string, error) {
	suffix := ""
	if goos == "windows" {
		suffix = ".exe"
	}
	required := []string{"clivm" + suffix, "clivmd" + suffix, "clivm-relay" + suffix}
	allowed := map[string]bool{"clivm-macos-helper": true, "clivm-vz-runner": true, "clivm-macos-encoder": true, "clivm-vz.entitlements": true}
	for _, name := range required {
		allowed[name] = true
	}
	var files []string
	seen := make(map[string]bool)
	remaining := int64(maxExpanded)
	write := func(name string, src io.Reader) error {
		// release.yml uses tar ./*, which preserves the leading "./".
		name = strings.TrimPrefix(name, "./")
		if !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, `/\:`) || seen[name] {
			return fmt.Errorf("invalid or duplicate archive entry %q", name)
		}
		seen[name] = true
		if len(seen) > 256 {
			return errors.New("too many archive entries")
		}
		mode := os.FileMode(0644)
		switch {
		case allowed[name]:
			files = append(files, name)
			if name != "clivm-vz.entitlements" {
				mode = 0755
			}
		case name == "SKILL.md":
		case strings.HasPrefix(name, "skill-reference-") && strings.HasSuffix(name, ".md"):
			ref := strings.TrimPrefix(name, "skill-reference-")
			if !filepath.IsLocal(ref) {
				return fmt.Errorf("invalid reference %q", name)
			}
			if err := os.MkdirAll(filepath.Join(stage, "references"), 0700); err != nil {
				return err
			}
			name = filepath.Join("references", ref)
		default:
			return nil // e.g. LICENSE and SOURCE.txt
		}
		f, err := os.OpenFile(filepath.Join(stage, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, io.LimitReader(src, remaining+1))
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if n == 0 || n > remaining {
			return fmt.Errorf("invalid expanded size for %q", name)
		}
		remaining -= n
		return nil
	}
	var err error
	if goos == "windows" {
		err = unzip(data, write)
	} else {
		err = untar(data, write)
	}
	if err != nil {
		return nil, err
	}
	for _, name := range required {
		if !seen[name] {
			return nil, fmt.Errorf("missing required binary %s", name)
		}
	}
	return files, nil
}

func untar(data []byte, write func(string, io.Reader) error) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	limited := &io.LimitedReader{R: gz, N: maxExpanded + 1}
	tr := tar.NewReader(limited)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// Read through the gzip trailer and verify its checksum.
			if _, err := io.Copy(io.Discard, limited); err != nil {
				return err
			}
			if limited.N == 0 {
				return errors.New("expanded archive too large")
			}
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("non-regular tar entry %q", h.Name)
		}
		if err := write(h.Name, tr); err != nil {
			return err
		}
	}
}

func unzip(data []byte, write func(string, io.Reader) error) error {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	for _, f := range z.File {
		if !f.Mode().IsRegular() {
			return fmt.Errorf("non-regular ZIP entry %q", f.Name)
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		if err := errors.Join(write(f.Name, src), src.Close()); err != nil {
			return err
		}
	}
	return nil
}

func checkWrapper(dest string, force bool) error {
	if force {
		return nil
	}
	path := filepath.Join(dest, "clivm")
	st, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("cannot replace non-regular file %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var prefix [2]byte
	_, err = io.ReadFull(f, prefix[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	if string(prefix[:]) == "#!" {
		return fmt.Errorf("refusing to overwrite wrapper script at %s; choose another --dir or pass --force (CLIVM_FORCE=1)", path)
	}
	return nil
}

func install(stage, dest string, files []string, force bool) error {
	// Preflight every destination before replacing the first binary.
	for _, name := range files {
		path := filepath.Join(dest, name)
		st, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && !st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("cannot replace non-regular file %s", path)
		}
	}
	if err := checkWrapper(dest, force); err != nil {
		return err
	}
	for _, name := range files {
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(dest, name)); err != nil {
			return err
		}
	}
	return nil
}
