package qemu

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Disk buses accepted by Config.DiskBus. Windows ships an NVMe driver, so
// nvme boots templates that do not have the virtio-win viostor driver.
const (
	DiskBusVirtio = "virtio"
	DiskBusNVMe   = "nvme"
)

// Options that would make QEMU open a window, take over the terminal or
// replace the loopback VNC and QMP endpoints that CLIVM manages.
var reservedArgs = map[string]bool{
	"display": true, "vnc": true, "spice": true, "nographic": true, "curses": true,
	"qmp": true, "qmp-pretty": true, "monitor": true, "mon": true, "daemonize": true,
}

func (c Config) validate() error {
	switch c.DiskBus {
	case DiskBusVirtio, DiskBusNVMe:
	default:
		return fmt.Errorf("unsupported QEMU disk bus %q: use %s or %s", c.DiskBus, DiskBusVirtio, DiskBusNVMe)
	}
	if strings.HasPrefix(c.DisplayDevice, "-") || strings.IndexFunc(c.DisplayDevice, unicode.IsSpace) >= 0 {
		return fmt.Errorf("invalid QEMU display device %q", c.DisplayDevice)
	}
	if c.Resolution != "" {
		if _, _, err := ParseResolution(c.Resolution); err != nil {
			return err
		}
		if !strings.HasPrefix(c.DisplayDevice, "virtio-gpu") {
			return fmt.Errorf("resolution %s requires a virtio-gpu display device, not %s", c.Resolution, c.DisplayDevice)
		}
		if strings.Contains(c.DisplayDevice, "xres=") || strings.Contains(c.DisplayDevice, "yres=") {
			return errors.New("set the resolution either in the display device or separately, not both")
		}
	}
	return CheckExtraArgs(c.ExtraArgs)
}

// CheckExtraArgs rejects user-supplied QEMU arguments that would open a
// window, take over the terminal or replace an endpoint CLIVM manages.
func CheckExtraArgs(args []string) error {
	for _, arg := range args {
		if name, ok := strings.CutPrefix(arg, "-"); ok {
			name, _, _ = strings.Cut(strings.TrimPrefix(name, "-"), "=")
			if reservedArgs[name] {
				return fmt.Errorf("extra QEMU argument %s is managed by CLIVM", arg)
			}
		}
	}
	return nil
}

// ParseResolution accepts WIDTHxHEIGHT, for example 1920x1080.
func ParseResolution(s string) (width, height int, err error) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	width, ew := strconv.Atoi(w)
	height, eh := strconv.Atoi(h)
	if !ok || ew != nil || eh != nil || width < 320 || height < 200 || width > 16384 || height > 16384 {
		return 0, 0, fmt.Errorf("invalid resolution %q: expected WIDTHxHEIGHT such as 1920x1080", s)
	}
	return width, height, nil
}

// displayDevice returns the device for the instance in dir, which has a copy
// of its template's record.
func (c Config) displayDevice(dir string) string {
	switch {
	case c.DisplayDevice == "" && ReadPrepared(dir) != nil:
		return "virtio-gpu-pci"
	case c.DisplayDevice == "":
		return "ramfb"
	case c.Resolution == "":
		return c.DisplayDevice
	}
	w, h, _ := ParseResolution(c.Resolution)
	return fmt.Sprintf("%s,xres=%d,yres=%d", c.DisplayDevice, w, h)
}

// bootindex makes the firmware try this disk first. When NVRAM has no
// Windows Boot Manager entry, EDK2 still boots the removable-media path
// \EFI\BOOT\BOOTAA64.EFI instead of dropping into the UEFI Shell.
func (c Config) diskDevice() string {
	if c.DiskBus == DiskBusNVMe {
		return "nvme,drive=os,serial=clivm-os,bootindex=0"
	}
	return "virtio-blk-pci,drive=os,bootindex=0"
}
