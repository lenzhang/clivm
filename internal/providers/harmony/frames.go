package harmony

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"sync/atomic"
	"time"
	"unsafe"
)

// SharedFrames reads the screen that DevEco's emulator shares with other
// programs when started with -streamOutput. The memory starts with a packed
// header, followed by the newest picture:
//
//	0  uint32 magic        24 uint32 width
//	4  uint32 ready        28 uint32 height
//	8  uint64 frame index  32 uint32 format, 0 for RGBA
//	16 uint64 time in µs   36 uint32 encoding, 0 for none
//	                       40 uint32 size of the picture in bytes
//
// The emulator writes only when the screen changes.
type SharedFrames struct{ mem []byte }

const (
	framesMagic  = 0x52464d48
	framesHeader = 44
	maxFrameSide = 16384
)

var errNoFrame = errors.New("the emulator has not shared a picture yet")

// SharedFramesName is the name of the memory of the emulator at target.
func SharedFramesName(target string) (string, error) {
	port, err := targetPort(target)
	if err != nil {
		return "", err
	}
	return "/emu-shm-frame-" + port, nil
}

// OpenSharedFrames maps the memory. It is an error if no emulator made it.
func OpenSharedFrames(name string) (*SharedFrames, error) {
	mem, err := mapShared(name)
	if err != nil {
		return nil, fmt.Errorf("shared emulator screen %s: %w", name, err)
	}
	f := &SharedFrames{mem}
	if len(mem) < framesHeader || binary.LittleEndian.Uint32(mem) != framesMagic {
		f.Close()
		return nil, fmt.Errorf("shared emulator screen %s: unknown format", name)
	}
	return f, nil
}

func (f *SharedFrames) Close() error {
	mem := f.mem
	f.mem = nil
	return unmapShared(mem)
}

// Index grows with each picture.
func (f *SharedFrames) Index() uint64 {
	return atomic.LoadUint64((*uint64)(unsafe.Pointer(&f.mem[8])))
}

// Picture returns the newest picture and when the emulator wrote it. The
// pixels are the shared memory itself, which the emulator overwrites with the
// next picture.
func (f *SharedFrames) Picture() (*image.RGBA, time.Time, error) {
	if atomic.LoadUint32((*uint32)(unsafe.Pointer(&f.mem[4]))) == 0 {
		return nil, time.Time{}, errNoFrame
	}
	field := func(at int) int { return int(binary.LittleEndian.Uint32(f.mem[at:])) }
	w, h, size := field(24), field(28), field(40)
	if w < 1 || h < 1 || w > maxFrameSide || h > maxFrameSide || field(32) != 0 || field(36) != 0 || size != w*h*4 || size > len(f.mem)-framesHeader {
		return nil, time.Time{}, fmt.Errorf("shared emulator screen: unsupported picture of %dx%d, format %d, encoding %d, %d bytes", w, h, field(32), field(36), size)
	}
	at := time.UnixMicro(int64(binary.LittleEndian.Uint64(f.mem[16:])))
	return &image.RGBA{Pix: f.mem[framesHeader:][:size:size], Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, at, nil
}
