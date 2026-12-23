package apple

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// ErrSimulatorBuild is the counterpart of ErrDeviceBuild.
var ErrSimulatorBuild = errors.New("vphone: this app is built for the iOS Simulator, and a virtual iPhone runs device builds: build with -sdk iphoneos -destination generic/platform=iOS, or start the session without --provider vphone")

// deviceBuild is an app for iPhones, as an IPA file.
type deviceBuild struct {
	IPA, AppID, BuildID string
	temporary           bool
}

func (b *deviceBuild) Close() {
	if b.temporary {
		os.Remove(b.IPA)
	}
}

// CheckDeviceBuild tells whether path is an app that a virtual iPhone runs.
func CheckDeviceBuild(ctx context.Context, path string) error {
	b, err := inspectBuild(ctx, path, false)
	if err == nil {
		b.Close()
	}
	return err
}

// openBuild reads an .ipa, or packs an .app folder into one.
func openBuild(ctx context.Context, path string) (*deviceBuild, error) {
	return inspectBuild(ctx, path, true)
}

func inspectBuild(ctx context.Context, name string, pack bool) (*deviceBuild, error) {
	st, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	switch ext := strings.ToLower(filepath.Ext(filepath.Clean(name))); {
	case ext == ".ipa" && st.Mode().IsRegular():
		archive, err := zip.OpenReader(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		defer archive.Close()
		var app string
		for _, f := range archive.File {
			// Payload/Demo.app/Info.plist
			if dir, file := path.Split(f.Name); file == "Info.plist" && path.Dir(path.Clean(dir)) == "Payload" && path.Ext(path.Clean(dir)) == ".app" {
				app = path.Clean(dir)
				break
			}
		}
		if app == "" {
			return nil, fmt.Errorf("%s has no app in Payload", name)
		}
		b, err := readBuild(ctx, archive, app)
		if err != nil {
			return nil, err
		}
		b.IPA = name
		return b, nil
	case ext == ".app" && st.IsDir():
		b, err := readBuild(ctx, os.DirFS(name), ".")
		if err != nil || !pack {
			return b, err
		}
		b.temporary = true
		b.IPA, err = packApp(ctx, name)
		return b, err
	}
	return nil, errors.New("vphone: expected an .ipa file or an .app folder built for iPhones")
}

func readBuild(ctx context.Context, files fs.FS, app string) (*deviceBuild, error) {
	info, err := fs.ReadFile(files, path.Join(app, "Info.plist"))
	if err != nil {
		return nil, err
	}
	key := func(name string) (string, error) {
		cmd := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", name, "raw", "-o", "-", "--", "-")
		cmd.Stdin = bytes.NewReader(info)
		out, err := cmd.Output()
		value := strings.TrimSpace(string(out))
		if err != nil || value == "" || value != path.Base(value) || value == "." || value == ".." {
			return "", fmt.Errorf("no valid %s in the app's Info.plist", name)
		}
		return value, nil
	}
	b := &deviceBuild{}
	if b.AppID, err = key("CFBundleIdentifier"); err != nil {
		return nil, err
	}
	exe, err := key("CFBundleExecutable")
	if err != nil {
		return nil, err
	}
	f, err := files.Open(path.Join(app, exe))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	platforms, err := MachOPlatforms(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", exe, err)
	}
	for _, platform := range platforms {
		switch platform {
		case PLATFORM_IOS:
			b.BuildID = fmt.Sprintf("%x", sha256.Sum256(data))
			return b, nil
		case PLATFORM_IOSSIMULATOR:
			err = ErrSimulatorBuild
		}
	}
	return nil, errors.Join(err, fmt.Errorf("%s is not built for iPhones", exe))
}

// packApp writes an .app folder as a temporary IPA. It does not compress, as
// the file goes no further than a guest on this computer.
func packApp(ctx context.Context, dir string) (name string, err error) {
	out, err := os.CreateTemp("", "clivm-*.ipa")
	if err != nil {
		return "", err
	}
	defer func() {
		if err = errors.Join(err, out.Close()); err != nil {
			os.Remove(out.Name())
		}
	}()
	w := zip.NewWriter(out)
	root := path.Join("Payload", filepath.Base(filepath.Clean(dir)))
	err = filepath.WalkDir(dir, func(file string, e fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return cmp.Or(ctx.Err(), err)
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name, h.Method = path.Join(root, filepath.ToSlash(rel)), zip.Store
		if e.IsDir() {
			h.Name += "/"
		}
		to, err := w.CreateHeader(h)
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			return nil
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(file)
			if err == nil {
				_, err = io.WriteString(to, target)
			}
			return err
		case !info.Mode().IsRegular():
			return fmt.Errorf("unexpected file %s in the app", rel)
		}
		from, err := os.Open(file)
		if err != nil {
			return err
		}
		defer from.Close()
		_, err = io.Copy(to, from)
		return err
	})
	return out.Name(), errors.Join(err, w.Close())
}
