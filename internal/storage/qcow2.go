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
