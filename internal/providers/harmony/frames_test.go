//go:build darwin || linux

package harmony

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// shareFrames makes the memory that an emulator would make.
func shareFrames(t *testing.T, name string, size int) []byte {
	t.Helper()
	var fd int
	var err error
	if isDarwin {
		p, _ := unix.BytePtrFromString(name)
		r, _, errno := unix.Syscall(sysShmOpen, uintptr(unsafe.Pointer(p)), unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
		if fd = int(r); errno != 0 {
			err = errno
		}
	} else {
		fd, err = unix.Open("/dev/shm"+name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	t.Cleanup(func() { removeShared(name) })
	if err = unix.Ftruncate(fd, int64(size)); err != nil {
		t.Fatal(err)
	}
	mem, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(mem) })
	return mem
}

func TestSharedFrames(t *testing.T) {
	name := fmt.Sprintf("/clivm-test-%d", os.Getpid())
	if _, err := OpenSharedFrames(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	const w, h = 3, 2
	mem := shareFrames(t, name, framesHeader+w*h*4)
	if _, err := OpenSharedFrames(name); err == nil || !strings.Contains(err.Error(), "unknown format") {
		t.Fatal(err)
	}
	put := func(at int, v uint32) { binary.LittleEndian.PutUint32(mem[at:], v) }
	put(0, framesMagic)
	f, err := OpenSharedFrames(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, _, err := f.Picture(); !errors.Is(err, errNoFrame) {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Microsecond)
	binary.LittleEndian.PutUint64(mem[8:], 7)
	binary.LittleEndian.PutUint64(mem[16:], uint64(now.UnixMicro()))
	put(4, 1)
	put(24, w)
	put(28, h)
	put(40, w*h*4)
	copy(mem[framesHeader+(1*w+2)*4:], []byte{1, 2, 3, 255})
	img, at, err := f.Picture()
	if err != nil || f.Index() != 7 || !at.Equal(now) || img.Rect.Dx() != w || img.Rect.Dy() != h || img.RGBAAt(2, 1) != (color.RGBA{1, 2, 3, 255}) {
		t.Fatal(img, at, err)
	}
	// A header must never lead beyond the memory.
	for at, v := range map[int]uint32{24: 1 << 20, 28: 0, 32: 1, 36: 1, 40: w*h*4 + 4} {
		old := binary.LittleEndian.Uint32(mem[at:])
		put(at, v)
		if _, _, err := f.Picture(); err == nil {
			t.Errorf("field at %d accepted %d", at, v)
		}
		put(at, old)
	}
	put(28, h+1)
	put(40, w*(h+1)*4)
	if f.mem = f.mem[:framesHeader+w*h*4]; true { // the mapping ends at a page
		if _, _, err := f.Picture(); err == nil {
			t.Error("accepted a picture larger than the memory")
		}
	}
	if err := removeShared(name); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSharedFrames(name); err == nil {
		t.Fatal("still there")
	}
}
