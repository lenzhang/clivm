package torture

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

func (a *Instance) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	return a.capture(ctx, epoch, "png")
}

func (a *Instance) CaptureSVG(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	return a.capture(ctx, epoch, "svg")
}

func (a *Instance) capture(ctx context.Context, epoch uint64, format string) (*p.FramePacket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !a.ready() {
		return nil, errOffline
	}
	if a.epoch != epoch {
		return nil, fmt.Errorf("stale epoch %d", epoch)
	}
	return a.render(format)
}

// A compact 3x5 font keeps the streamed PNG usable without a system font.
const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-()?"

var glyphs = []int{0x2bed, 0x6bae, 0x3923, 0x6b6e, 0x79a7, 0x79a4, 0x396b, 0x5bed, 0x7497, 0x124a, 0x5bad, 0x4927, 0x5fed, 0x5f7d, 0x2b6a, 0x6ba4, 0x2b7b, 0x6bad, 0x388e, 0x7492, 0x5b6f, 0x5b6a, 0x5bfd, 0x5aad, 0x5a92, 0x72a7, 0x7b6f, 0x3497, 0x73e7, 0x73cf, 0x5bc9, 0x79cf, 0x79ef, 0x7249, 0x7bef, 0x7bcf, 0x1c0, 0x2922, 0x4494, 0x7282}

func (a *Instance) render(format string) (*p.FramePacket, error) {
	a.frame++
	packet := &p.FramePacket{FrameID: a.frame, SessionID: a.session, Epoch: a.epoch, Format: format, Width: 320, Height: 480, Scale: 1, Captured: time.Now()}
	if a.faults.BrokenGraphics {
		return packet, nil
	}
	var buf bytes.Buffer
	svg := format == "svg"
	var img *image.RGBA
	if svg {
		fmt.Fprint(&buf, `<svg xmlns="http://www.w3.org/2000/svg" width="320" height="480">`)
	} else {
		img = image.NewRGBA(image.Rect(0, 0, 320, 480))
	}
	rect := func(x, y, w, h, rgb int) {
		if svg {
			fmt.Fprintf(&buf, `<rect x="%d" y="%d" width="%d" height="%d" fill="#%06x"/>`, x, y, w, h, rgb)
			return
		}
		c := color.RGBA{byte(rgb >> 16), byte(rgb >> 8), byte(rgb), 255}
		draw.Draw(img, image.Rect(x, y, x+w, y+h), image.NewUniform(c), image.Point{}, draw.Src)
	}
	label := func(x, y int, text string) {
		if svg {
			fmt.Fprintf(&buf, `<text x="%d" y="%d" fill="white" font-family="sans-serif">%s</text>`, x, y+14, html.EscapeString(text))
			return
		}
		for _, ch := range strings.ToUpper(text) {
			if i := strings.IndexRune(alphabet, ch); i >= 0 {
				for bit := 0; bit < 15; bit++ {
					if glyphs[i]&(1<<(14-bit)) != 0 {
						rect(x+bit%3*3, y+bit/3*3, 3, 3, 0xffffff)
					}
				}
			}
			x += 12
			if x > 296 {
				break
			}
		}
	}
	rect(0, 0, 320, 480, 0x101d35)
	nodes := a.nodes()
	if a.modal {
		nodes = a.overlay().Actions
		label(34, 192, "Allow Camera?")
	}
	for _, n := range nodes {
		b := n.Bounds
		bg := 0x243453
		if n.Interactive {
			bg = 0x11685c
		}
		text := n.Name + " " + n.Value
		if n.ParentItem != "" {
			bg = 0xa43850
			text = "Delete " + n.ParentItem
		}
		if n.Ref == "@e_crash" && a.crashed {
			text = "Renderer exited"
		}
		rect(b.X, b.Y, b.W, b.H, bg)
		label(b.X+10, b.Y+12, text)
	}
	label(24, 440, fmt.Sprintf("Frame %d", a.frame))
	rect(int(a.frame%300), 468, 20, 6, 0x51dfbe)
	if svg {
		fmt.Fprint(&buf, "</svg>")
	} else if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	packet.Data = buf.Bytes()
	return packet, nil
}

func dynamic(first, second *p.FramePacket) bool {
	if len(first.Data) == 0 || bytes.Equal(first.Data, second.Data) {
		return false
	}
	for _, f := range []*p.FramePacket{first, second} {
		img, err := png.Decode(bytes.NewReader(f.Data))
		if err != nil || img.At(int(f.FrameID%300), 468) == img.At(0, 0) {
			return false
		}
	}
	return true
}
