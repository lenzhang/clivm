package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
)

// Five columns by seven rows, with the low bit at the top of each column.
// Keeping the font here makes the framebuffer independent of guest font files.
var glyphs = map[rune][5]byte{
	'A': {126, 9, 9, 9, 126}, 'B': {127, 73, 73, 73, 54}, 'C': {62, 65, 65, 65, 34},
	'D': {127, 65, 65, 34, 28}, 'E': {127, 73, 73, 73, 65}, 'F': {127, 9, 9, 9, 1},
	'G': {62, 65, 73, 73, 122}, 'H': {127, 8, 8, 8, 127}, 'I': {65, 65, 127, 65, 65},
	'J': {32, 64, 65, 63, 1}, 'K': {127, 8, 20, 34, 65}, 'L': {127, 64, 64, 64, 64},
	'M': {127, 2, 12, 2, 127}, 'N': {127, 4, 8, 16, 127}, 'O': {62, 65, 65, 65, 62},
	'P': {127, 9, 9, 9, 6}, 'Q': {62, 65, 81, 33, 94}, 'R': {127, 9, 25, 41, 70},
	'S': {38, 73, 73, 73, 50}, 'T': {1, 1, 127, 1, 1}, 'U': {63, 64, 64, 64, 63},
	'V': {31, 32, 64, 32, 31}, 'W': {127, 32, 24, 32, 127}, 'X': {99, 20, 8, 20, 99},
	'Y': {7, 8, 112, 8, 7}, 'Z': {97, 81, 73, 69, 67},
	'0': {62, 81, 73, 69, 62}, '1': {0, 66, 127, 64, 0}, '2': {98, 81, 73, 73, 70},
	'3': {34, 65, 73, 73, 54}, '4': {24, 20, 18, 127, 16}, '5': {39, 69, 69, 69, 57},
	'6': {60, 74, 73, 73, 48}, '7': {1, 113, 9, 5, 3}, '8': {54, 73, 73, 73, 54},
	'9': {6, 73, 73, 41, 30}, ' ': {}, '.': {0, 96, 96}, ':': {0, 54, 54}, '-': {8, 8, 8, 8, 8},
	'/': {32, 16, 8, 4, 2}, '_': {64, 64, 64, 64, 64}, '#': {20, 127, 20, 127, 20},
	'?': {2, 1, 81, 9, 6}, '@': {62, 65, 93, 85, 94}, '+': {8, 8, 62, 8, 8},
}

func (a *app) render() *image.RGBA {
	a.frame++
	if a.lab != nil {
		return a.lab.Render(a.hostname, a.kernel, a.clock(), a.frame)
	}
	img := image.NewRGBA(image.Rect(0, 0, 800, 480))
	const (
		navy  = 0x122842
		teal  = 0x006b63
		mint  = 0x63f4cf
		white = 0xffffff
		muted = 0x496780
	)
	box := func(x, y, w, h, c int) {
		ink := color.RGBA{uint8(c >> 16), uint8(c >> 8), uint8(c), 255}
		draw.Draw(img, image.Rect(x, y, x+w, y+h), image.NewUniform(ink), image.Point{}, draw.Src)
	}
	text := func(x, y, size, c int, s string) {
		for _, r := range strings.ToUpper(s) {
			if x+5*size > 745 {
				break
			}
			g, ok := glyphs[r]
			if !ok {
				g = glyphs['?']
			}
			for i, bits := range g {
				for j := 0; j < 7; j++ {
					if bits&(1<<j) != 0 {
						box(x+i*size, y+j*size, size, size, c)
					}
				}
			}
			x += size * 6
		}
	}
	box(0, 0, 800, 480, 0xf1f6fa)
	box(0, 0, 800, 96, navy)
	text(40, 20, 3, white, "CLIVM / "+a.hostname)
	text(550, 23, 2, mint, fmt.Sprintf("FRAME #%06d", a.frame))
	text(40, 60, 2, 0xb1cbdf, a.kernel+" / "+a.path)
	if a.running {
		text(40, 120, 2, muted, "NAME")
		border := 0xb6cbd8
		if a.focused {
			border = teal
		}
		box(40, 150, 720, 64, border)
		box(43, 153, 714, 58, white)
		text(56, 172, 3, navy, a.state.Name)
		box(40, 236, 212, 60, teal)
		text(92, 256, 3, white, "Submit")
		box(268, 236, 180, 60, 0xdbe7ef)
		text(313, 256, 3, navy, "Reset")
		text(530, 259, 2, muted, fmt.Sprintf("SUBMISSIONS %d", a.state.Count))
	}
	box(40, 324, 720, 64, 0xc9f3e8)
	box(40, 324, 6, 64, teal)
	text(58, 346, 3, teal, a.status())
	text(40, 426, 2, navy, "APP CLOCK  "+a.clock().Format("2006-01-02 15:04:05.000 UTC"))
	box(0, 472, 800, 8, navy)
	box(int(a.frame%94)*8, 472, 48, 8, mint)
	return img
}

func (a *app) png() ([]byte, error) {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	err := enc.Encode(&b, a.render())
	return b.Bytes(), err
}
