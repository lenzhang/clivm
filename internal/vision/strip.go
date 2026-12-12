package vision

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"sort"
)

// BuildContactStrip samples the timeline at evenly spaced positions, picking
// the nearest visually distinct alternative when a screen repeats.
func BuildContactStrip(frames [][]byte, maxCols int) ([]byte, error) {
	if len(frames) == 0 || maxCols <= 0 {
		return nil, errors.New("strip needs frames and a positive column count")
	}
	type tile struct {
		index int
		img   image.Image
	}
	var tiles []tile
	seen := make(map[[16 * 16 * 3]byte]bool)
	tried := make([]bool, len(frames))
	count := min(len(frames), maxCols)
	height := 360
	for i := 0; i < count; i++ {
		center := i * (len(frames) - 1) / max(1, count-1)
		found := false
		for d := 0; d < len(frames) && !found; d++ {
			for _, idx := range []int{center - d, center + d} {
				if idx < 0 || idx >= len(frames) || tried[idx] {
					continue
				}
				tried[idx] = true
				img, err := png.Decode(bytes.NewReader(frames[idx]))
				if err != nil {
					return nil, err
				}
				// Quantize a small color grid so encoding changes and minor noise
				// alone don't cost a column.
				var sig [16 * 16 * 3]byte
				for j := 0; j < 16*16; j++ {
					r, g, b, _ := img.At((2*(j%16)+1)*img.Bounds().Dx()/32, (2*(j/16)+1)*img.Bounds().Dy()/32).RGBA()
					sig[j*3], sig[j*3+1], sig[j*3+2] = byte(r>>11), byte(g>>11), byte(b>>11)
				}
				if seen[sig] {
					continue
				}
				seen[sig] = true
				height = min(height, img.Bounds().Dy())
				tiles = append(tiles, tile{idx, img})
				found = true
				break
			}
		}
		if !found {
			break
		}
	}
	sort.Slice(tiles, func(i, j int) bool { return tiles[i].index < tiles[j].index })
	const gap = 8
	width := gap
	widths := make([]int, len(tiles))
	for i, t := range tiles {
		bounds := t.img.Bounds()
		widths[i] = max(1, int(math.Round(float64(bounds.Dx()*height)/float64(bounds.Dy()))))
		width += widths[i] + gap
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height+2*gap))
	draw.Draw(dst, dst.Rect, image.NewUniform(color.RGBA{15, 23, 42, 255}), image.Point{}, draw.Src)
	x := gap
	for i, t := range tiles {
		boxScale(dst, image.Rect(x, gap, x+widths[i], gap+height), t.img)
		x += widths[i] + gap
	}
	return encodePNG(dst)
}

// boxScale averages each source pixel block in premultiplied RGBA space.
func boxScale(dst *image.RGBA, rect image.Rectangle, src image.Image) {
	w, h := rect.Dx(), rect.Dy()
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var r, g, b, a, n uint64
			for j := y * sh / h; j < (y+1)*sh/h; j++ {
				for i := x * sw / w; i < (x+1)*sw/w; i++ {
					red, green, blue, alpha := src.At(i, j).RGBA()
					r += uint64(red)
					g += uint64(green)
					b += uint64(blue)
					a += uint64(alpha)
					n += 257
				}
			}
			dst.SetRGBA(rect.Min.X+x, rect.Min.Y+y, color.RGBA{uint8(r / n), uint8(g / n), uint8(b / n), uint8(a / n)})
		}
	}
}
