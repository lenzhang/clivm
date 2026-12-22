package qemu

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

// MinWindowsDiskBytes is the smallest template disk that leaves room for
// virtio drivers, the .NET helper and typical app installs.
const MinWindowsDiskBytes = 40 << 30

// TemplateNotes lists problems found by reading a powered-off Windows
// template from the host, keyed by a short name. It cannot see inside the
// guest file system, so a missing driver or helper only shows up at boot.
func TemplateNotes(dir string) map[string]string {
	notes := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(dir, nvram)); err == nil && !hasUTF16(data, "Windows Boot Manager") {
		notes["boot entry"] = `uefi_nvram.fd has no "Windows Boot Manager" entry. CLIVM boots the disk first, so the firmware falls back to \EFI\BOOT\BOOTAA64.EFI. Run clivm template prepare --target windows, or setup.ps1 in the guest, to write the entry`
	}
	for _, name := range []string{disk, "disk.raw", "disk.img"} {
		size, err := diskSize(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil && size < MinWindowsDiskBytes {
			notes["disk size"] = fmt.Sprintf("%s is %d GiB. Drivers and app installs can fill it. Run clivm template prepare --target windows, which grows it to 64 GiB, or power off, run qemu-img resize %s 64G and run setup.ps1 -ExtendSystemDrive in the guest", name, size>>30, name)
		}
		break
	}
	return notes
}

func hasUTF16(data []byte, s string) bool {
	units := utf16.Encode([]rune(s))
	needle := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(needle[2*i:], u)
	}
	return bytes.Contains(data, needle)
}

// diskSize returns the virtual size of a qcow2 image or the size of a raw one.
func diskSize(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var header [32]byte
	if _, err := io.ReadFull(f, header[:]); err == nil && string(header[:4]) == "QFI\xfb" {
		return int64(binary.BigEndian.Uint64(header[24:])), nil
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// TailFile returns up to the last 20 lines of a log file, bounded to 4 KiB,
// so the fatal line printed last by QEMU, swtpm or an emulator is kept.
func TailFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > 4096 {
		f.Seek(-4096, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// clockSkewError explains a guest clock that differs from the host by more
// than five seconds. A difference of whole hours is a time zone offset.
func clockSkewError(skewMS int64) error {
	skew := time.Duration(skewMS) * time.Millisecond
	direction := "ahead of"
	if skew < 0 {
		direction, skew = "behind", -skew
	}
	msg := fmt.Sprintf("guest clock is %s %s the host, more than the 5s limit", skew.Round(time.Second), direction)
	if hours := skew.Round(15 * time.Minute); hours >= 15*time.Minute && (skew-hours).Abs() < time.Minute {
		msg += ". That is a time zone offset: Windows reads the UTC hardware clock as local time. Run setup.ps1 from this CLIVM version in the guest, or set HKLM\\SYSTEM\\CurrentControlSet\\Control\\TimeZoneInformation\\RealTimeIsUniversal to DWORD 1, then shut down"
	}
	return errors.New(msg)
}

// startupError keeps err wrapped and adds what QEMU and swtpm printed.
func (p *WindowsHVFProvider) startupError(i *instance, err error) error {
	var extra string
	if tail := TailFile(filepath.Join(i.dir, "runtime.log")); tail != "" {
		extra += "\nruntime.log:\n" + tail
	}
	if !p.cfg.DisableTPM {
		extra += "\nhint: QEMU uses swtpm for the TPM. Set CLIVM_QEMU_DISABLE_TPM=1 to rule it out"
	}
	return fmt.Errorf("%w%s", err, extra)
}

// probeState records the restore barrier's attempts to reach the guest helper.
type probeState struct {
	attempts, replies int
	lastErr           error
	graphics          bool
}

// barrierFailure explains which step failed, with a screendump saved
// outside the instance directory so it outlives the failed session.
func (p *WindowsHVFProvider) barrierFailure(i *instance, cause error, s probeState, waited time.Duration) error {
	var b strings.Builder
	if s.replies == 0 {
		fmt.Fprintf(&b, "guest helper did not answer on %s (guest TCP %d) within %s after %d attempts", i.endpoint, p.cfg.GuestPort, waited.Round(100*time.Millisecond), s.attempts)
		if s.lastErr != nil {
			fmt.Fprintf(&b, ", last error: %v", s.lastErr)
		}
	} else {
		fmt.Fprintf(&b, "guest helper answered %d times but graphics_ok stayed false", s.replies)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var frame []byte
	err := i.command(ctx, func(c *QMPClient) error {
		status, err := c.QueryStatus(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "\n  QEMU: %s", status.Status)
		frame, _, _, err = c.ScreendumpPNG(ctx, i.dir)
		return err
	})
	if err != nil {
		fmt.Fprintf(&b, "\n  QEMU monitor: %v", err)
	}
	if len(frame) > 0 {
		if path, err := p.saveDiagnostic(i, frame); err == nil {
			fmt.Fprintf(&b, "\n  screen: %s", path)
		}
	}
	notes := TemplateNotes(i.template)
	for _, key := range slices.Sorted(maps.Keys(notes)) {
		fmt.Fprintf(&b, "\n  template %s: %s", key, notes[key])
	}
	switch {
	case s.replies > 0:
		b.WriteString("\n  hint: the helper could not see its color markers through DXGI. Use a display driver with Desktop Duplication (ramfb only offers the 1024x768 Basic Display Adapter; virtio-gpu-pci needs viogpudo) and a helper built from this release")
	case refused(s.lastErr):
		b.WriteString("\n  hint: the guest network is up but nothing listens on TCP 7733. Install ClivmWinHelper with provisioning/setup.ps1 (see native/win-helper/PROTOCOL.md) and sign in a console user")
	default:
		b.WriteString("\n  hint: the guest never accepted the connection. Check the screen: Windows may be stuck in the UEFI Shell or at INACCESSIBLE_BOOT_DEVICE (no viostor driver: set CLIVM_QEMU_DISK_BUS=nvme), or the guest firewall drops TCP 7733. If it is still starting, the host is busy: raise CLIVM_QEMU_BOOT_TIMEOUT. If the desktop is up, the helper was too slow for the 45 seconds that Windows allows at boot: templates prepared by this version allow 15 minutes, so run clivm template prepare again")
	}
	if cause != nil {
		return fmt.Errorf("%s: %w", b.String(), cause)
	}
	return errors.New(b.String())
}

// QEMU's user network accepts the host connection itself and closes it when
// the guest resets the forwarded one.
func refused(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}

func (p *WindowsHVFProvider) saveDiagnostic(i *instance, png []byte) (string, error) {
	dir := p.cfg.DiagnosticsDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(i.dir), "diagnostics")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(i.dir)+"-barrier.png")
	return path, os.WriteFile(path, png, 0600)
}
