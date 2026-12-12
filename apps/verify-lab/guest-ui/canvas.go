package guestui

import (
	"image"
	"image/color"
	"image/draw"
	"math"
)

type rgb uint32

func (v rgb) color() color.RGBA { return color.RGBA{byte(v >> 16), byte(v >> 8), byte(v), 255} }

type canvas struct{ *image.RGBA }

func (c canvas) fill(b image.Rectangle, v rgb) {
	b = b.Intersect(c.Bounds())
	if b.Empty() {
		return
	}
	if b.Dx()*b.Dy() <= 16 {
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				c.SetRGBA(x, y, v.color())
			}
		}
		return
	}
	draw.Draw(c, b, image.NewUniform(v.color()), image.Point{}, draw.Src)
}
func (c canvas) mix(x, y int, v rgb, alpha int) {
	if alpha <= 0 || !image.Pt(x, y).In(c.Bounds()) {
		return
	}
	p := c.Pix[c.PixOffset(x, y):][:3]
	color := v.color()
	for i, t := range [3]byte{color.R, color.G, color.B} {
		p[i] = byte((int(p[i])*(255-alpha) + int(t)*alpha) / 255)
	}
}

// Rasterize just the corner arcs at fractional coverage, leaving the large
// solid spans to image/draw.
func (c canvas) round(b image.Rectangle, r int, v rgb) {
	r = min(r, b.Dx()/2, b.Dy()/2)
	c.fill(image.Rect(b.Min.X, b.Min.Y+r, b.Max.X, b.Max.Y-r), v)
	for i := 0; i < r; i++ {
		dy := float64(r-i) - .5
		dx := math.Sqrt(float64(r*r) - dy*dy)
		left, right := b.Min.X+r-int(dx), b.Max.X-r+int(dx)
		alpha := int(255 * (dx - float64(int(dx))))
		for _, y := range [2]int{b.Min.Y + i, b.Max.Y - i - 1} {
			c.fill(box(left, y, right-left, 1), v)
			c.mix(left-1, y, v, alpha)
			c.mix(right, y, v, alpha)
		}
	}
}
func (c canvas) dot(p image.Point, r int, v rgb) { c.round(box(p.X-r, p.Y-r, 2*r, 2*r), r, v) }
func (c canvas) ring(p image.Point, r, width, opacity int, v rgb) {
	for y := -r - 1; y <= r+1; y++ {
		for x := -r - 1; x <= r+1; x++ {
			d := math.Abs(math.Hypot(float64(x), float64(y)) - float64(r))
			a := min(1., float64(width+1)/2-d)
			if a > 0 {
				c.mix(p.X+x, p.Y+y, v, int(a*float64(opacity)))
			}
		}
	}
}
func (c canvas) shade(opacity uint8) {
	draw.Draw(c, c.Bounds(), image.NewUniform(color.RGBA{2, 6, 18, opacity}), image.Point{}, draw.Over)
}
