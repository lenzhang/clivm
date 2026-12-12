package hybrid

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"

	"clivm/internal/protocol"
)

// SemanticsNode is the JSON contract for the debug semantics endpoint.
// Rect coordinates are local. Transform is a column-major Flutter Matrix4
// from this node to its parent. Offset is an optional parent-space translation.
type SemanticsNode struct {
	Label      string                                                                `json:"label"`
	Value      string                                                                `json:"value"`
	Identifier string                                                                `json:"identifier"`
	Rect       struct{ Left, Top, Right, Bottom, X, Y, Width, Height, W, H float64 } `json:"rect"`
	Offset     struct{ X, Y float64 }                                                `json:"offset"`
	Transform  []float64                                                             `json:"transform"`
	Flags      map[string]bool                                                       `json:"flags"`
	Children   []SemanticsNode                                                       `json:"children"`
}

type matrix [16]float64

var identity = matrix{0: 1, 5: 1, 10: 1, 15: 1}

func (m matrix) mul(b matrix) (out matrix) {
	for i := 0; i < 4; i++ {
		for j := 0; j < 4; j++ {
			for k := 0; k < 4; k++ {
				out[i*4+j] += m[k*4+j] * b[i*4+k]
			}
		}
	}
	return out
}

func (m matrix) bounds(host protocol.Rect, scale, x, y, w, h float64) (protocol.Rect, error) {
	left, top, right, bottom := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, u := range []float64{x, x + w} {
		for _, v := range []float64{y, y + h} {
			z := m[3]*u + m[7]*v + m[15]
			if z == 0 {
				return protocol.Rect{}, errors.New("invalid Flutter projection")
			}
			px := (m[0]*u + m[4]*v + m[12]) / z
			py := (m[1]*u + m[5]*v + m[13]) / z
			left, right = min(left, px), max(right, px)
			top, bottom = min(top, py), max(bottom, py)
		}
	}
	if right <= left || bottom <= top {
		return protocol.Rect{}, nil
	}
	return screenRect(host, scale, left, top, right-left, bottom-top), nil
}

func (n SemanticsNode) convert(host protocol.UINode, scale float64, parent matrix) ([]protocol.UINode, error) {
	if n.Flags["isHidden"] {
		return nil, nil
	}
	local := identity
	if len(n.Transform) != 0 {
		if len(n.Transform) != 16 {
			return nil, errors.New("expected a Flutter Matrix4")
		}
		local = matrix(n.Transform)
	}
	offset := identity
	offset[12], offset[13] = n.Offset.X, n.Offset.Y
	transform := parent.mul(offset).mul(local)
	var children []protocol.UINode
	for _, child := range n.Children {
		nodes, err := child.convert(host, scale, transform)
		if err != nil {
			return nil, err
		}
		children = append(children, nodes...)
	}
	r := n.Rect
	x, y := r.Left+r.X, r.Top+r.Y
	w, h := max(r.Width, r.W, r.Right-r.Left), max(r.Height, r.H, r.Bottom-r.Top)
	if w <= 0 || h <= 0 {
		return children, nil
	}
	bounds, err := transform.bounds(host.Bounds, scale, x, y, w, h)
	if err != nil {
		return nil, err
	}
	if bounds.W == 0 || bounds.H == 0 {
		return children, nil
	}
	f := n.Flags
	enabled, present := f["isEnabled"]
	node := protocol.UINode{WindowID: host.WindowID, ParentItem: host.Ref, Name: n.Label, TestID: n.Identifier,
		Value: n.Value, Role: "text", Enabled: !present || enabled, Focused: f["isFocused"], Bounds: bounds, Children: children}
	toggled, hasToggle := f["isToggled"]
	checked, hasCheck := f["isChecked"]
	switch {
	case f["isTextField"]:
		node.Role = "textbox"
	case hasToggle || f["hasToggledState"]:
		node.Role = "switch"
	case hasCheck || f["hasCheckedState"]:
		node.Role = "checkbox"
	case f["isButton"]:
		node.Role = "button"
	case f["isLink"]:
		node.Role = "link"
	case f["isHeader"]:
		node.Role = "heading"
	case len(children) > 0:
		node.Role = "group"
	}
	node.Interactive = f["isButton"] || f["isTextField"] || f["isLink"] || node.Role == "switch" || node.Role == "checkbox"
	if node.Value == "" && (node.Role == "switch" || node.Role == "checkbox") {
		node.Value = strconv.FormatBool(toggled || checked)
	}
	return []protocol.UINode{node}, nil
}

// InspectFlutter reads one root SemanticsNode (which may be a bounds-free
// group) from the loopback debug service.
func InspectFlutter(ctx context.Context, baseURL string, host protocol.UINode, scale float64) (HybridSource, error) {
	src := source(Flutter, host)
	var root SemanticsNode
	if err := getJSON(ctx, strings.TrimRight(baseURL, "/")+"/clivm/flutter/semantics", &root); err != nil {
		return src, err
	}
	if scale <= 0 {
		scale = 1
	}
	nodes, err := root.convert(host, scale, identity)
	src.Nodes = nodes
	return src, err
}
