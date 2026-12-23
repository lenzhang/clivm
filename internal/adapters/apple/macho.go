package apple

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	MH_MAGIC_64           = 0xfeedfacf
	FAT_MAGIC             = 0xcafebabe
	FAT_MAGIC_64          = 0xcafebabf
	LC_BUILD_VERSION      = 0x32
	PLATFORM_MACOS        = 1
	PLATFORM_IOS          = 2
	PLATFORM_IOSSIMULATOR = 7
)

var ErrDeviceBuild = errors.New("apple-simctl: real-device iOS binary (PLATFORM_IOS), rebuild the .app for iOS Simulator (iphonesimulator SDK), or run this one on a virtual iPhone if clivm doctor lists vphone (clivm up --provider vphone)")

// MachOPlatforms reads only headers and command prefixes. Unrelated load
// commands are opaque, including commands from newer SDKs.
func MachOPlatforms(r io.ReaderAt, size int64) ([]uint32, error) {
	var h [32]byte
	if size < 8 {
		return nil, io.ErrUnexpectedEOF
	}
	if _, err := r.ReadAt(h[:8], 0); err != nil {
		return nil, err
	}
	var order binary.ByteOrder = binary.BigEndian
	magic := order.Uint32(h[:])
	if magic != FAT_MAGIC && magic != FAT_MAGIC_64 {
		order = binary.LittleEndian
		magic = order.Uint32(h[:])
	}
	if magic != FAT_MAGIC && magic != FAT_MAGIC_64 {
		platform, err := thinPlatform(r, size)
		if err != nil {
			return nil, err
		}
		return []uint32{platform}, nil
	}
	stride := int64(20)
	if magic == FAT_MAGIC_64 {
		stride = 32
	}
	n := int64(order.Uint32(h[4:]))
	if n == 0 || n > 128 || 8+n*stride > size {
		return nil, errors.New("invalid universal Mach-O architecture table")
	}
	var platforms []uint32
	for i := int64(0); i < n; i++ {
		if _, err := r.ReadAt(h[:stride], 8+i*stride); err != nil {
			return nil, err
		}
		off, length := int64(order.Uint32(h[8:])), int64(order.Uint32(h[12:]))
		if stride == 32 {
			off, length = int64(order.Uint64(h[8:])), int64(order.Uint64(h[16:]))
		}
		if off < 8+n*stride || length < 32 || off > size-length {
			return nil, errors.New("invalid universal Mach-O slice")
		}
		platform, err := thinPlatform(io.NewSectionReader(r, off, length), length)
		if err != nil {
			return nil, fmt.Errorf("slice %d: %w", i, err)
		}
		platforms = append(platforms, platform)
	}
	return platforms, nil
}

func thinPlatform(r io.ReaderAt, size int64) (uint32, error) {
	var h [32]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return 0, err
	}
	var order binary.ByteOrder = binary.LittleEndian
	if order.Uint32(h[:]) != MH_MAGIC_64 {
		order = binary.BigEndian
	}
	if order.Uint32(h[:]) != MH_MAGIC_64 {
		return 0, errors.New("expected 64-bit Mach-O executable")
	}
	count := order.Uint32(h[16:])
	end := 32 + int64(order.Uint32(h[20:]))
	if end > size || int64(count)*8 > end-32 {
		return 0, errors.New("invalid Mach-O command table")
	}
	off := int64(32)
	var platform uint32
	for i := uint32(0); i < count; i++ {
		if end-off < 8 {
			return 0, io.ErrUnexpectedEOF
		}
		if _, err := r.ReadAt(h[:8], off); err != nil {
			return 0, err
		}
		length := int64(order.Uint32(h[4:]))
		if length < 8 || length > end-off {
			return 0, errors.New("invalid Mach-O command size")
		}
		if order.Uint32(h[:]) == LC_BUILD_VERSION {
			if length < 24 {
				return 0, io.ErrUnexpectedEOF
			}
			if _, err := r.ReadAt(h[:4], off+8); err != nil {
				return 0, err
			}
			if platform != 0 && platform != order.Uint32(h[:]) {
				return 0, errors.New("conflicting Mach-O platforms")
			}
			platform = order.Uint32(h[:])
		}
		off += length
	}
	if platform == 0 {
		return 0, errors.New("missing Mach-O LC_BUILD_VERSION")
	}
	return platform, nil
}

func ValidateSimulatorBinary(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	platforms, err := MachOPlatforms(f, stat.Size())
	if err != nil {
		return err
	}
	for _, v := range platforms {
		if v == PLATFORM_IOSSIMULATOR {
			return nil
		}
	}
	for _, v := range platforms {
		if v == PLATFORM_IOS {
			return ErrDeviceBuild
		}
	}
	return fmt.Errorf("apple-simctl: expected iOS Simulator .app, found Mach-O platforms %v (macOS=1)", platforms)
}
