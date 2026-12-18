package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type TierConfig struct {
	TemplateRoot, EphemeralRoot, ArchiveRoot string
}

func ResolveTierConfig() TierConfig {
	root := strings.TrimSpace(os.Getenv("CLIVM_EPHEMERAL_DIR"))
	if root == "" {
		root = filepath.Join(os.TempDir(), "clivm-ephemeral")
	}
	return TierConfig{
		TemplateRoot:  strings.TrimSpace(os.Getenv("CLIVM_TEMPLATE_DIR")),
		EphemeralRoot: root,
		ArchiveRoot:   strings.TrimSpace(os.Getenv("CLIVM_ARCHIVE_DIR")),
	}
}

// DetectDiskFormat only reads the magic. qemu-img info can block acquiring
// POSIX locks on network mounts.
func DetectDiskFormat(ctx context.Context, _ string, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected regular disk: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var magic [4]byte
	_, err = io.ReadFull(f, magic[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	if string(magic[:]) == "QFI\xfb" {
		return "qcow2", nil
	}
	return "raw", nil
}

// Read the virtual size ourselves so create -u never reopens or locks the
// backing file, even briefly. Both qcow2 v2 and v3 store size at offset 24.
func backingSize(path, format string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("expected regular disk: %s", path)
	}
	switch format {
	case "raw":
		return info.Size(), nil
	case "qcow2":
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		var header [32]byte
		if _, err = io.ReadFull(f, header[:]); err != nil {
			return 0, err
		}
		version := binary.BigEndian.Uint32(header[4:])
		if string(header[:4]) != "QFI\xfb" || (version != 2 && version != 3) {
			return 0, errors.New("invalid qcow2 backing header")
		}
		return int64(binary.BigEndian.Uint64(header[24:])), nil
	default:
		return 0, fmt.Errorf("unsupported backing format %q", format)
	}
}

func CreateQCOW2Overlay(ctx context.Context, qemuImgBin, backingPath, backingFmt, targetPath string) (report CloneReport, err error) {
	start := time.Now()
	defer func() { report.DurationMS = time.Since(start).Milliseconds() }()
	if err = ctx.Err(); err != nil {
		return report, err
	}
	if qemuImgBin == "" {
		qemuImgBin = "qemu-img"
	}
	if report.SourcePath, err = filepath.Abs(backingPath); err != nil {
		return report, err
	}
	if report.TargetPath, err = filepath.Abs(targetPath); err != nil {
		return report, err
	}
	if backingFmt == "" {
		backingFmt, err = DetectDiskFormat(ctx, qemuImgBin, report.SourcePath)
		if err != nil {
			return report, err
		}
	}
	size, err := backingSize(report.SourcePath, backingFmt)
	if err != nil {
		return report, err
	}
	if size <= 0 {
		return report, errors.New("invalid backing size")
	}
	// qemu-img otherwise truncates existing files, including the base if
	// targetPath aliases it. Reserve a private, new destination first.
	out, err := os.OpenFile(report.TargetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return report, err
	}
	defer func() {
		if err != nil {
			os.Remove(report.TargetPath)
		}
	}()
	if err = out.Close(); err != nil {
		return report, err
	}
	output, err := exec.CommandContext(ctx, qemuImgBin, "create", "-f", "qcow2", "-F", backingFmt,
		"-b", report.SourcePath, report.TargetPath, "-u", strconv.FormatInt(size, 10)).CombinedOutput()
	if ctx.Err() != nil {
		return report, ctx.Err()
	}
	if err != nil {
		return report, fmt.Errorf("qemu-img create: %w: %s", err, output)
	}
	report.Method = MethodQCOW2
	return report, nil
}

// QCOW2Backing reads only the local header, without opening or locking the
// backing image. A relative backing name is relative to the image itself.
func QCOW2Backing(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var h [20]byte
	if _, err = io.ReadFull(f, h[:]); err != nil {
		return "", err
	}
	if string(h[:4]) != "QFI\xfb" {
		return "", errors.New("invalid qcow2 magic")
	}
	off, n := binary.BigEndian.Uint64(h[8:]), binary.BigEndian.Uint32(h[16:])
	if off == 0 && n == 0 {
		return "", nil
	}
	if off < 20 || off > 2<<20 || n == 0 || n > 1023 {
		return "", errors.New("invalid qcow2 backing header")
	}
	b := make([]byte, n)
	if _, err = f.ReadAt(b, int64(off)); err != nil {
		return "", err
	}
	name := string(b)
	if strings.ContainsAny(name, "\x00\r\n") || strings.Contains(name, ":") && filepath.VolumeName(name) == "" {
		return "", errors.New("expected local qcow2 backing path")
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(filepath.Dir(path), name)
	}
	return filepath.Abs(name)
}

// SnapshotBase returns the immutable image for a new overlay. When a template
// moved, only a private copy in the instance directory is ever rebased.
func SnapshotBase(ctx context.Context, bin, src, template, dir string) (string, error) {
	backing, err := QCOW2Backing(src)
	if err != nil || backing == "" {
		return src, err
	}
	if st, err := os.Stat(backing); err == nil && st.Mode().IsRegular() {
		return src, nil
	}
	if template == "" {
		return "", errors.New("missing local base template")
	}
	local, err := filepath.Abs(template)
	if err != nil {
		return "", err
	}
	format, err := DetectDiskFormat(ctx, bin, local)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, "base-"+filepath.Base(src))
	if _, err = NewDriver().CloneFile(ctx, src, dst); err != nil {
		return "", err
	}
	if err = os.Chmod(dst, 0600); err != nil {
		return "", err
	}
	if bin == "" {
		bin = "qemu-img"
	}
	if out, err := exec.CommandContext(ctx, bin, "rebase", "-u", "-f", "qcow2", "-F", format, "-b", local, dst).CombinedOutput(); err != nil {
		return "", fmt.Errorf("qemu-img rebase: %w: %s", err, out)
	}
	return dst, nil
}

// CloneSnapshotDisk normally needs only a CoW file clone. A privately
// rebased base is destroyed with its instance, so fold it into the saved
// image before the new snapshot can outlive that instance.
func CloneSnapshotDisk(ctx context.Context, driver Driver, bin, src, dst string) error {
	if filepath.Ext(src) == ".qcow2" {
		if backing, err := QCOW2Backing(src); err == nil && filepath.Dir(backing) == filepath.Dir(src) {
			// QEMU still owns the writable drive lock while the VM is paused.
			tmp := dst + ".delta"
			if _, err = driver.CloneFile(ctx, src, tmp); err != nil {
				return err
			}
			defer os.Remove(tmp)
			return ConvertQCOW2(ctx, bin, tmp, dst)
		}
	}
	_, err := driver.CloneFile(ctx, src, dst)
	return err
}

func ConvertQCOW2(ctx context.Context, bin, src, dst string) error {
	if bin == "" {
		bin = "qemu-img"
	}
	// Reserve a new output before invoking a tool that truncates its target.
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	input := "driver=qcow2,file.filename=" + strings.ReplaceAll(src, ",", ",,") + ",backing.read-only=on,backing.file.locking=off"
	if out, err := exec.CommandContext(ctx, bin, "convert", "--image-opts", "-O", "qcow2", input, dst).CombinedOutput(); err != nil {
		os.Remove(dst)
		return fmt.Errorf("qemu-img convert: %w: %s", err, out)
	}
	return nil
}
