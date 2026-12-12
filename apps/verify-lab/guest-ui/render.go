package guestui

import (
	"fmt"
	"image"
	"math"
	"strings"
	"time"
)

type palette struct{ bg, shadow, panel, border, ink, muted, accent, tint, primary, weak, track rgb }

var light = palette{0xeef3fa, 0xdce5f2, 0xffffff, 0xd4dfee, 0x14284a, 0x506786, 0x304fde, 0xe9eeff, 0x3453dd, 0xf4f7fc, 0xa1b1cb}
var dark = palette{0x101929, 0x0a1221, 0x1b2940, 0x30425e, 0xf3f7ff, 0xabbfdb, 0xacbcff, 0x2b4070, 0x5067e3, 0x223450, 0x53688a}

const white = 0xffffff
const mint = 0x45e7b8

func (c canvas) card(b image.Rectangle, p palette) {
	c.round(b.Add(image.Pt(0, 3)), 17, p.shadow)
	c.round(b, 17, p.border)
	c.round(b.Inset(1), 16, p.panel)
}
func (c canvas) logo(x, y int) {
	c.round(box(x, y, 30, 30), 9, 0x405bf2)
	for i := 0; i < 3; i++ {
		c.round(box(x+6+i*7, y+13-i*4, 4, 11+i*2), 2, []rgb{white, white, mint}[i])
	}
}
func (c canvas) header(l Lab, p palette, host, kernel string, now time.Time, frame uint64) {
	c.fill(c.Bounds(), p.bg)
	banner := l.banner()
	if l.Mobile {
		c.label(30, 17, 1, p.ink, "9:41")
		c.round(box(161, 10, 110, 30), 15, 0x050914)
		c.dot(image.Pt(254, 25), 5, 0x182641)
		for i := 0; i < 4; i++ {
			c.fill(box(346+i*5, 29-i*3, 3, 4+i*3), p.ink)
		}
		c.round(box(375, 20, 24, 13), 4, p.ink)
		c.round(box(377, 22, 20, 9), 2, p.bg)
		c.round(box(378, 23, 16, 7), 1, p.ink)
		c.fill(box(400, 24, 2, 5), p.ink)
		c.logo(19, 54)
		c.label(61, 61, 1, p.ink, l.Title())
	} else {
		// Angular, layered wallpaper behind the floating window.
		for y := 0; y < 640; y++ {
			base, mid, tip := rgb(0x152d64), rgb(0x214791), rgb(0x315cc1)
			if l.Dark {
				base, mid, tip = 0x061129, 0x11224b, 0x1c3772
			}
			c.fill(box(0, y, 1024, 1), base)
			c.fill(box(620-y, y, 620, 1), mid)
			c.fill(box(977-y, y, 730, 1), tip)
		}
		c.round(box(29, 30, 966, 586), 23, 0x102354)
		c.round(box(30, 24, 964, 582), 22, p.bg)
		c.round(box(30, 24, 964, 53), 22, p.panel)
		c.fill(box(30, 51, 964, 27), p.panel)
		c.fill(box(30, 77, 964, 1), p.border)
		c.logo(58, 36)
		c.label(102, 43, 1, p.ink, l.Title())
		c.label(466, 43, 1, p.muted, clip(host, 16)+"  /  "+clip(kernel, 18))
		c.label(802, 43, 1, p.ink, now.Format("15:04:05"))
		for i, v := range []rgb{0x55caa3, 0xffbc54, 0xff767b} {
			c.dot(image.Pt(914+i*20, 51), 6, v)
		}
	}
	c.round(banner, 11, 0x142f54)
	y := center(banner).Y
	c.dot(image.Pt(banner.Min.X+20, y), 6, 0x236263)
	c.dot(image.Pt(banner.Min.X+20, y), 3+int(frame/8%2), mint)
	c.label(banner.Min.X+36, y-8, 1, mint, "Last Action:")
	c.label(banner.Min.X+142, y-8, 1, white, clip(l.Last, (banner.Dx()-199)/8))
	for i := 0; i < 5; i++ {
		h := 4 + int(10*(1+math.Sin(float64(frame)*.38+float64(i)))/2)
		c.round(box(banner.Max.X-40+5*i, y-h/2, 3, h), 1, mint)
	}
}

func (c canvas) control(n Node, l Lab, p palette, frame uint64) {
	b := n.Bounds
	x, y := b.Min.X, center(b).Y
	switch n.Role {
	case "button":
		bg, ink, s := p.primary, rgb(white), 1
		switch n.ID {
		case "btn_inc1":
			s = 2
		case "btn_inc5":
			s, bg, ink = 2, p.tint, p.accent
		case "btn_zero":
			bg, ink = p.weak, p.ink
		case "btn_inspector":
			bg, ink = p.tint, p.accent
		}
		c.round(b, 11, bg)
		c.centered(center(b).X, y, s, ink, n.Label)
	case "switch":
		c.label(x, y-8, 1, p.ink, n.Label)
		track, knob := p.track, b.Max.X-31
		if n.Value == "ON" {
			track, knob = 0x079c81, b.Max.X-12
		}
		c.round(box(b.Max.X-43, y-12, 43, 24), 12, track)
		c.dot(image.Pt(knob, y), 9, white)
	case "textbox":
		border := p.border
		if n.Focused {
			c.round(b.Inset(-3), 14, p.tint)
			border = p.accent
		}
		c.round(b, 11, border)
		c.round(b.Inset(2), 9, p.weak)
		draft := []rune(l.Draft)
		draft = draft[:min(l.typed, len(draft))]
		draft = draft[max(0, len(draft)-(b.Dx()-26)/8):]
		c.label(x+12, y-8, 1, p.ink, string(draft))
		if !n.Focused && len(draft) == 0 {
			c.label(x+12, y-8, 1, p.muted, "Enter a task...")
		}
		if n.Focused && (frame%15 < 9 || l.typed < len([]rune(l.Draft))) {
			c.fill(box(x+13+8*len(draft), y-10, 2, 20), p.accent)
		}
	case "text":
		if n.ID == "tv_counter" {
			c.label(x, y-16, 2, p.ink, clip(n.Label, 18))
			c.round(box(b.Max.X-58, y-12, 58, 24), 12, p.tint)
			c.centered(b.Max.X-29, y, 1, p.accent, "TAPS")
		} else {
			ink := p.muted
			if n.ID == "tv_selected" && l.Selected != 0 {
				ink = p.accent
			}
			c.label(x, y-8, 1, ink, clip(n.Label, b.Dx()/8))
		}
	case "list":
		c.list(l, p, n)
	}
}

func (c canvas) list(l Lab, p palette, n Node) {
	b := n.Bounds
	sub := canvas{c.SubImage(b).(*image.RGBA)}
	scroll := l.scroll()
	for i := 1; i <= 16; i++ {
		row := l.row(i, scroll)
		r := row.Bounds
		if !r.Overlaps(b) {
			continue
		}
		y := center(r).Y
		ink, bg := p.ink, p.panel
		if i%2 == 1 {
			bg = p.weak
		}
		if i == l.Selected {
			bg, ink = p.tint, p.accent
		}
		sub.round(r.Inset(1), 9, bg)
		// A miniature color-coded stack and a radio mark flank each list row.
		color := []rgb{0x5675ea, 0x09a78f, 0xe28d42, 0x9b6cda}[(i-1)%4]
		for k := 0; k < 3; k++ {
			sub.round(box(r.Min.X+14, y-6+5*k, 14-3*k, 3), 1, color)
		}
		sub.label(r.Min.X+46, y-8, 1, ink, row.Label)
		mark := image.Pt(r.Max.X-24, y)
		sub.ring(mark, 7, 2, 255, p.track)
		if i == l.Selected {
			sub.dot(mark, 8, p.primary)
			sub.dot(mark, 3, white)
		}
	}
	h := b.Dy() * 6 / 16
	top := b.Min.Y + int(math.Round(scroll*float64(b.Dy()-h)/10))
	c.round(box(b.Max.X-6, b.Min.Y, 6, b.Dy()), 3, p.border)
	c.round(box(b.Max.X-6, top, 6, h), 3, p.accent)
	title := l.layout().list.Min
	c.label(title.X+20, title.Y+17, 1, p.muted, "ITEMS")
	c.label(b.Max.X-104, title.Y+17, 1, p.accent, fmt.Sprintf("%02d - %02d / 16", l.offset+1, l.offset+6))
}

func (c canvas) inspector(l Lab, p palette) {
	dy := 0
	if l.Mobile {
		dy = int(400 * (1 - ease(l.sheetAge, 6)))
	}
	c.shade(145)
	delta := image.Pt(0, dy)
	b := l.layout().modal.Add(delta)
	c.card(b, p)
	if l.Mobile {
		c.round(box(187, b.Min.Y+12, 58, 5), 2, p.track)
	}
	for _, n := range l.inspector() {
		n.Bounds = n.Bounds.Add(delta)
		b := n.Bounds
		y := center(b).Y
		switch n.ID {
		case "inspector_title":
			c.centered(center(b).X, y, 2, p.ink, n.Label)
		case "btn_close_inspector":
			c.control(n, l, p, 0)
		default:
			c.fill(box(b.Min.X, b.Max.Y-1, b.Dx(), 1), p.border)
			c.label(b.Min.X, y-8, 1, p.muted, n.Label)
			c.label(b.Max.X-len(n.Value)*8, y-8, 1, p.accent, n.Value)
		}
	}
}

func (c canvas) cursor(l Lab) {
	at := l.pointer()
	t := l.age
	if !l.Mobile && !l.dragging {
		t -= 4
	}
	if l.pressed {
		t = 1
	}
	if l.dragging && t < 13 {
		// Sample the same eased curve as the cursor, with a fading tail.
		for k := max(0, t-6); k < min(t, 6); k++ {
			l.age = k
			a := l.pointer()
			l.age++
			d := l.pointer().Sub(a)
			for j := 0; j < 40; j++ {
				c.dot(a.Add(d.Mul(j).Div(40)), max(1, 7-(t-k)), 0x5cd2d9)
			}
		}
	}
	if t >= 0 && t < 10 {
		c.ring(at, 11+3*t, 3, 240-24*t, 0x37dcca)
		c.ring(at, 8+2*t, 2, 250-25*t, white)
		if l.Mobile {
			c.ring(at, 14, 10, 90-9*t, 0x6e9cff)
			c.ring(at, 11, 3, 255-25*t, white)
		}
	}
	if l.Mobile {
		return
	}
	arrow := []string{"#", "##", "#X#", "#XX#", "#XXX#", "#XXXX#", "#XXXXX#", "#XXXXXX#", "#XXXXXXX#", "#XXXXXXXX#", "#XXXXXXXXX#", "#XXXXXXXXXX#", "#XXXXXXXXXXX#", "#XXXXXXXXXXXX#", "#XXXXXX#######", "#XXX#XXX#", "#XX##XXX#", "#X#  #XXX#", "##   #XXX#", "#     #XXX#", "      #XXX#", "       ###"}
	for y, line := range arrow {
		for x, ch := range strings.TrimRight(line, " ") {
			if ch == ' ' {
				continue
			}
			ink := rgb(white)
			if ch == 'X' {
				ink = 0x081831
			}
			c.fill(box(at.X+x, at.Y+y, 1, 1), ink)
		}
	}
}

// Render produces an opaque native-resolution framebuffer without host fonts,
// windowing services or input devices.
func (l Lab) Render(host, kernel string, now time.Time, frame uint64) *image.RGBA {
	c := canvas{image.NewRGBA(image.Rectangle{Max: l.Size()})}
	p := light
	if l.Dark {
		p = dark
	}
	c.header(l, p, host, kernel, now, frame)
	g := l.layout()
	for _, b := range []image.Rectangle{g.counter, g.form, g.settings, g.list} {
		c.card(b, p)
	}
	c.label(g.form.Min.X+18, g.form.Min.Y+15, 1, p.muted, "TASK FORM")
	if l.Focused {
		c.label(g.form.Max.X-146, g.form.Min.Y+15, 1, p.accent, "Enter to submit")
	}
	c.label(g.settings.Min.X+18, g.settings.Min.Y+11, 1, p.muted, "SETTINGS")
	for _, n := range l.controls() {
		c.control(n, l, p, frame)
	}
	if l.Modal {
		c.inspector(l, p)
	}
	if l.Mobile {
		c.round(box(149, 846, 134, 5), 3, p.ink)
	}
	c.cursor(l)
	return c.RGBA
}
