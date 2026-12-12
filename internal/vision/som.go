// Package vision produces headless UI evidence from device screenshots.
package vision

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"slices"
	"strconv"
	"strings"

	"clivm/internal/protocol"
)

type Mark struct {
	Index  int           `json:"index"`
	Ref    string        `json:"ref"`
	Role   string        `json:"role"`
	Name   string        `json:"name"`
	TestID string        `json:"test_id"`
	Bounds protocol.Rect `json:"bounds"`
}

// Alternate warm and cool colors. Each tag has contrasting black or white ink.
var palette = [...]color.RGBA{
	{0, 114, 178, 255}, {230, 159, 0, 255}, {0, 158, 115, 255}, {204, 121, 167, 255},
	{86, 180, 233, 255}, {213, 94, 0, 255}, {240, 228, 66, 255}, {86, 55, 148, 255},
}

// Eight pixels per row, MSB on the left.
var glyphs = map[rune][12]byte{
	'#': {0, 0x24, 0x24, 0x7e, 0x7e, 0x24, 0x24, 0x7e, 0x7e, 0x24, 0x24},
	'0': {0, 0x3c, 0x66, 0x66, 0x66, 0x66, 0x66, 0x66, 0x66, 0x66, 0x3c},
	'1': {0, 0x18, 0x38, 0x78, 0x18, 0x18, 0x18, 0x18, 0x18, 0x18, 0x7e},
	'2': {0, 0x3c, 0x66, 0x66, 0x06, 0x0c, 0x18, 0x30, 0x60, 0x60, 0x7e},
	'3': {0, 0x3c, 0x66, 0x06, 0x06, 0x1c, 0x06, 0x06, 0x06, 0x66, 0x3c},
	'4': {0, 0x0c, 0x1c, 0x3c, 0x6c, 0x6c, 0x6c, 0x7e, 0x0c, 0x0c, 0x0c},
	'5': {0, 0x7e, 0x60, 0x60, 0x60, 0x7c, 0x06, 0x06, 0x06, 0x66, 0x3c},
	'6': {0, 0x1c, 0x30, 0x60, 0x60, 0x7c, 0x66, 0x66, 0x66, 0x66, 0x3c},
	'7': {0, 0x7e, 0x06, 0x06, 0x0c, 0x0c, 0x18, 0x18, 0x30, 0x30, 0x30},
	'8': {0, 0x3c, 0x66, 0x66, 0x66, 0x3c, 0x66, 0x66, 0x66, 0x66, 0x3c},
	'9': {0, 0x3c, 0x66, 0x66, 0x66, 0x66, 0x3e, 0x06, 0x06, 0x0c, 0x38},
}

func encodePNG(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	err := png.Encode(&b, img)
	return b.Bytes(), err
}

// AnnotateSetOfMarks numbers visible nodes in preorder. Mark bounds stay in
// device space even when only part of the element is on screen.
func AnnotateSetOfMarks(pngBytes []byte, nodes []protocol.UINode) ([]byte, []Mark, error) {
	src, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, nil, err
	}
	dst := image.NewRGBA(src.Bounds())
	draw.Draw(dst, dst.Rect, src, image.Point{}, draw.Src)
	var marks []Mark
	var visit func([]protocol.UINode)
	visit = func(nodes []protocol.UINode) {
		for _, n := range nodes {
			b := n.Bounds
			r := image.Rect(b.X, b.Y, b.X+b.W, b.Y+b.H).Intersect(dst.Rect)
			if b.W > 0 && b.H > 0 && !r.Empty() && (n.Interactive || strings.TrimSpace(n.Name) != "") {
				fill := image.NewUniform(palette[len(marks)%len(palette)])
				marks = append(marks, Mark{len(marks) + 1, n.Ref, n.Role, n.Name, n.TestID, b})
				x, y, u, v := r.Min.X, r.Min.Y, r.Max.X, r.Max.Y
				for _, edge := range []image.Rectangle{
					image.Rect(x, y, u, y+2), image.Rect(x, v-2, u, v),
					image.Rect(x, y, x+2, v), image.Rect(u-2, y, u, v),
				} {
					draw.Draw(dst, edge.Intersect(r), fill, image.Point{}, draw.Src)
				}
			}
			visit(n.Children)
		}
	}
	visit(nodes)
	// Draw badges last so later borders cannot cross the text.
	var placed []image.Rectangle
	for i, m := range marks {
		label := "#" + strconv.Itoa(m.Index)
		tag := badgeRect(dst.Rect, m.Bounds, 8*len(label)+6, placed)
		placed = append(placed, tag)
		drawBadge(dst, tag, label, palette[i%len(palette)])
	}
	data, err := encodePNG(dst)
	return data, marks, err
}

// Prefer the top left. When nested nodes share a corner, try the other
// side of the border and nearby corners before allowing an overlap.
func badgeRect(screen image.Rectangle, b protocol.Rect, w int, placed []image.Rectangle) image.Rectangle {
	const h = 16
	clamp := func(x, y int) image.Rectangle {
		x = max(0, min(x, screen.Dx()-w))
		y = max(0, min(y, screen.Dy()-h))
		return image.Rect(x, y, x+w, y+h)
	}
	first := clamp(b.X, b.Y-h)
	for _, y := range []int{first.Min.Y, b.Y, first.Max.Y, b.Y + b.H - h, b.Y + b.H} {
		for _, x := range []int{first.Min.X, first.Max.X, first.Min.X - w, b.X + b.W - w} {
			tag := clamp(x, y)
			if !slices.ContainsFunc(placed, tag.Overlaps) {
				return tag
			}
		}
	}
	return first
}

func drawBadge(dst *image.RGBA, tag image.Rectangle, label string, bg color.RGBA) {
	x, y := tag.Min.X, tag.Min.Y
	draw.Draw(dst, tag, image.NewUniform(bg), image.Point{}, draw.Src)
	ink := color.RGBA{A: 255}
	if int(bg.R)*299+int(bg.G)*587+int(bg.B)*114 < 110000 {
		ink = color.RGBA{255, 255, 255, 255}
	}
	for i, c := range label {
		for j, row := range glyphs[c] {
			for k := 0; k < 8; k++ {
				if row&(0x80>>k) != 0 {
					dst.SetRGBA(x+3+i*8+k, y+2+j, ink)
				}
			}
		}
	}
}
