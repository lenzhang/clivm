package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"clivm/internal/bootstrap"
	p "clivm/internal/protocol"
	"clivm/internal/providers/darwin"
	"clivm/internal/providers/qemu"
	"clivm/internal/template"
)

// prepareMacOS installs macOS from a restore image, or starts from a VZ
// bundle, and turns it into a template clivmd can run.
func (c *command) prepareMacOS(o prepareOptions) (any, error) {
	if o.name == "" || strings.ContainsAny(o.name, `/\`) || o.name == "." || o.name == ".." {
		return nil, errors.New("expected template prepare --target macos --name NAME (--ipsw FILE | --download | --source BUNDLE)")
	}
	sources := 0
	for _, set := range []bool{o.ipsw != "", o.download, o.source != ""} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return nil, errors.New("give one of --ipsw FILE, --download or --source BUNDLE")
	}
	out := filepath.Join(o.out, o.name)
	if _, err := os.Lstat(out); err == nil {
		return nil, fmt.Errorf("%s already exists. Choose another --name or remove it", out)
	}
	size, err := qemu.ParseSize(o.diskSize)
	if err != nil {
		return nil, err
	}
	if o.ipsw != "" {
		if st, err := os.Stat(o.ipsw); err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("--ipsw %s is not a restore image file", o.ipsw)
		}
	}
	source := o.source
	if source != "" {
		if !darwin.IsVZBundle(source) && filepath.Base(source) == source && darwin.IsVZBundle(filepath.Join(o.out, source)) {
			source = filepath.Join(o.out, source)
		}
		if !darwin.IsVZBundle(source) {
			return nil, fmt.Errorf("%s is not a VZ macOS bundle (Disk.img, Aux.img, HardwareModel.bin and MachineIdentifier.bin)", o.source)
		}
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return nil, errors.New("macOS templates need an Apple silicon Mac")
	}
	say := func(line string) { fmt.Fprintf(os.Stderr, "%s  %s\n", time.Now().Format("15:04:05"), line) }
	runner, err := macTool(c.ctx, "clivm-vz-runner", say)
	if err != nil {
		return nil, err
	}
	helper := o.helper
	if helper == "" {
		if helper, err = macTool(c.ctx, "clivm-macos-helper", say); err != nil {
			return nil, err
		}
	}
	setup, err := template.GuestFile(p.TargetMacOS, "setup.sh")
	if err != nil {
		return nil, err
	}
	ipsw := o.ipsw
	if o.download {
		if ipsw, err = latestIPSW(c.ctx, runner, say); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(o.out, 0755); err != nil {
		return nil, err
	}
	report, err := darwin.PrepareMacOS(c.ctx, darwin.PrepareSpec{
		IPSW: ipsw, Source: source, Output: out, DiskGiB: int(size >> 30), Runner: runner, Helper: helper, Setup: setup,
		DiagnosticsDir: filepath.Join(o.out, ".prepare-diagnostics"), Progress: say,
	})
	if report != nil {
		if note := useMacOSTemplateNote(out); note != "" {
			if report.Notes == nil {
				report.Notes = map[string]string{}
			}
			report.Notes["next"] = note
		}
	}
	if report == nil {
		return nil, err
	}
	return report, err
}

// useMacOSTemplateNote says how to make clivmd use a new macOS template.
func useMacOSTemplateNote(out string) string {
	if abs, err := filepath.Abs(out); err == nil {
		out = abs
	}
	saved, _ := bootstrap.LoadHostConfig()
	current := saved.Effective().MacOSTemplate
	if current != "" && filepath.Clean(current) == out {
		return ""
	}
	if current == "" {
		return "clivmd has no macOS template yet. To use this one, run clivm setup --target macos --dir " + out
	}
	return fmt.Sprintf("clivmd starts macOS sessions from %s. To use this template, run clivm setup --target macos --dir %s", current, out)
}

// macTool finds a Swift tool: CLIVM_VZ_RUNNER for the runner, next to this
// clivm, in ~/.clivm/bin or on PATH. In a CLIVM checkout it builds it, and
// signs the runner with the virtualization entitlement.
func macTool(ctx context.Context, name string, say func(string)) (string, error) {
	if name == "clivm-vz-runner" {
		if path := strings.TrimSpace(os.Getenv("CLIVM_VZ_RUNNER")); path != "" {
			return path, nil
		}
	}
	var dirs []string
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(self))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".clivm", "bin"))
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		if st, err := os.Stat(path); err == nil && st.Mode()&0111 != 0 {
			return path, nil
		}
	}
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	pkg := map[string]string{"clivm-vz-runner": "macos-vz-runner", "clivm-macos-helper": "macos-helper"}[name]
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for ; ; dir = filepath.Dir(dir) {
		manifest := filepath.Join(dir, "native", pkg, "Package.swift")
		if _, err := os.Stat(manifest); err == nil {
			break
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("%s not found. Run clivm setup --target macos in a CLIVM checkout to build it", name)
		}
	}
	src := filepath.Join(dir, "native", pkg)
	say("Building " + name + " with Swift")
	if b, err := exec.CommandContext(ctx, "swift", "build", "--package-path", src, "-c", "release", "--product", name).CombinedOutput(); err != nil {
		return "", fmt.Errorf("swift build %s: %w\n%s", name, err, tail(b))
	}
	bin := filepath.Join(src, ".build", "release", name)
	if name == "clivm-vz-runner" {
		if b, err := exec.CommandContext(ctx, "codesign", "--force", "--sign", "-", "--entitlements",
			filepath.Join(src, "clivm-vz.entitlements"), bin).CombinedOutput(); err != nil {
			return "", fmt.Errorf("codesign %s: %w\n%s", name, err, tail(b))
		}
	}
	return bin, nil
}

// latestIPSW downloads the newest restore image this Mac supports to
// ~/.clivm/cache, resuming a partial download.
func latestIPSW(ctx context.Context, runner string, say func(string)) (string, error) {
	out, err := exec.CommandContext(ctx, runner, "inspect-host").Output()
	if err != nil {
		return "", fmt.Errorf("clivm-vz-runner inspect-host: %w", err)
	}
	var host struct {
		URL     string `json:"latest_url"`
		Version string `json:"latest_version"`
		Build   string `json:"latest_build"`
		Error   string `json:"catalog_error"`
	}
	if err := json.Unmarshal(out, &host); err != nil {
		return "", err
	}
	if host.URL == "" {
		return "", fmt.Errorf("Apple's restore image catalog is unavailable: %s", host.Error)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dst := filepath.Join(home, ".clivm", "cache", filepath.Base(host.URL))
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	say(fmt.Sprintf("Downloading macOS %s (%s) to %s", host.Version, host.Build, dst))
	return dst, resumeFetch(ctx, host.URL, dst, say)
}

// resumeFetch downloads url to dst through dst.part, continuing from what
// an earlier attempt left.
func resumeFetch(ctx context.Context, url, dst string, say func(string)) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	part := dst + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	have, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		have = 0
	default:
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	total := have + res.ContentLength
	buf := make([]byte, 1<<20)
	next := time.Now().Add(30 * time.Second)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			have += int64(n)
		}
		if time.Now().After(next) && total > 0 {
			say(fmt.Sprintf("Downloaded %.1f of %.1f GiB", float64(have)/(1<<30), float64(total)/(1<<30)))
			next = time.Now().Add(30 * time.Second)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("download stopped at %d bytes, run the command again to resume: %w", have, rerr)
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(part, dst)
}
