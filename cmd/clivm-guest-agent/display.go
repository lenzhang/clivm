package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"strconv"
	"sync"
	"time"
)

type framebuffer struct {
	file        *os.File
	size        image.Point
	stride, bpp int
	pixels      []byte
}

func openFramebuffer() (*framebuffer, error) {
	const base = "/sys/class/graphics/fb0/"
	var w, h int
	if _, err := fmt.Sscanf(systemFile(base+"virtual_size"), "%d,%d", &w, &h); err != nil {
		return nil, err
	}
	stride, _ := strconv.Atoi(systemFile(base + "stride"))
	bpp, _ := strconv.Atoi(systemFile(base + "bits_per_pixel"))
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 || (bpp != 16 && bpp != 24 && bpp != 32) || stride < w*bpp/8 || stride > (64<<20)/h {
		return nil, fmt.Errorf("unsupported framebuffer %dx%d stride %d bpp %d", w, h, stride, bpp)
	}
	f, err := os.OpenFile("/dev/fb0", os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	return &framebuffer{f, image.Pt(w, h), stride, bpp, make([]byte, stride*h)}, nil
}

// XRGB8888, RGB888 and RGB565 are little endian on the ARM64 guests.
// Keep pixels 1:1 and center the image on a larger fallback video mode.
func (fb *framebuffer) blit(src *image.RGBA) error {
	size := src.Bounds().Size()
	start := fb.size.Sub(size).Div(2)
	area := src.Bounds().Add(start).Intersect(image.Rectangle{Max: fb.size})
	for y := area.Min.Y; y < area.Max.Y; y++ {
		dst := fb.pixels[y*fb.stride+area.Min.X*(fb.bpp/8):]
		row := src.Pix[src.PixOffset(area.Min.X-start.X, y-start.Y):]
		for x := 0; x < area.Dx(); x++ {
			r, g, b := row[0], row[1], row[2]
			switch fb.bpp {
			case 16:
				dst[0], dst[1] = b>>3|(g&28)<<3, r&248|g>>5
			case 24, 32:
				dst[0], dst[1], dst[2] = b, g, r
				if fb.bpp == 32 {
					dst[3] = 255
				}
			}
			row = row[4:]
			dst = dst[fb.bpp/8:]
		}
	}
	_, err := fb.file.WriteAt(fb.pixels, 0)
	return err
}

type recorder struct {
	mu     sync.Mutex
	active bool
	frames [][]byte
	err    error
}

func (r *recorder) control(start bool) (object, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if start {
		if r.active {
			return nil, errors.New("already recording")
		}
		r.frames, r.err = nil, nil
	}
	r.active = start
	return object{"frames": len(r.frames), "fps": 15, "recording": start}, r.err
}
func (r *recorder) stream(w io.Writer) {
	r.mu.Lock()
	frames := r.frames
	r.mu.Unlock()
	// No old frame is reused by a subsequent recording. A slow download
	// therefore doesn't stall input, display or a new recording.
	if _, err := io.WriteString(w, "HTTP/1.1 200 OK\r\nContent-Type: application/x-tar\r\nConnection: close\r\n\r\n"); err != nil {
		return
	}
	tw := tar.NewWriter(w)
	defer tw.Close()
	for i, data := range frames {
		if tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("frame_%05d.png", i), Mode: 0600, Size: int64(len(data))}) != nil {
			return
		}
		if _, err := tw.Write(data); err != nil {
			return
		}
	}
}

func (a *app) display(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Second / 15)
	defer ticker.Stop()
	fb := a.fb
	if fb != nil {
		defer fb.file.Close()
	}
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		a.mu.Lock()
		a.lab.Tick()
		a.frame++
		l, clock, frame := *a.lab, a.clock(), a.frame
		a.mu.Unlock()

		// Take a value snapshot under the app lock, then do all device IO and
		// compression without holding up UI automation.
		r := &a.rec
		r.mu.Lock()
		if fb != nil || r.active {
			img := l.Render(a.hostname, a.kernel, clock, frame)
			if fb != nil {
				if err := fb.blit(img); err != nil {
					log.Printf("framebuffer write: %v", err)
					fb = nil
					a.mu.Lock()
					a.fbSize = image.Point{}
					a.mu.Unlock()
				}
			}
			if r.active {
				var b bytes.Buffer
				if r.err = enc.Encode(&b, img); r.err == nil {
					r.frames = append(r.frames, b.Bytes())
				}
				if r.err != nil || len(r.frames) >= 900 {
					r.active = false
				}
			}
		}
		r.mu.Unlock()
	}
}
