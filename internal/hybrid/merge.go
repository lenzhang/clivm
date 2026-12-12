// Package hybrid bridges loopback debug trees into device UI snapshots.
package hybrid

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"clivm/internal/protocol"
)

const (
	WebView = "webview"
	Flutter = "flutter"
)

// HybridSource carries device-pixel nodes already translated by Origin.X/Y.
// Leave HostRef empty to locate the first matching container by kind, or
// append at the root if the platform exposes no separate container.
type HybridSource struct {
	Kind     string
	HostRef  string
	WindowID string
	Origin   protocol.Rect
	Nodes    []protocol.UINode
}

func source(kind string, host protocol.UINode) HybridSource {
	return HybridSource{Kind: kind, HostRef: host.Ref, WindowID: host.WindowID, Origin: host.Bounds}
}

func screenRect(host protocol.Rect, scale, x, y, w, h float64) protocol.Rect {
	px := func(v float64) int { return int(math.Round(v * scale)) }
	return protocol.Rect{X: host.X + px(x), Y: host.Y + px(y), W: max(1, px(x+w)-px(x)), H: max(1, px(y+h)-px(y))}
}

func cloneTree(nodes []protocol.UINode) []protocol.UINode {
	out := slices.Clone(nodes)
	for i := range out {
		out[i].Children = cloneTree(out[i].Children)
	}
	return out
}

func walk(nodes []protocol.UINode, fn func(*protocol.UINode)) {
	for i := range nodes {
		fn(&nodes[i])
		walk(nodes[i].Children, fn)
	}
}

// GraftHybridNodes returns an independent snapshot. Native handles (including
// modal actions) are reserved before numbering any new subtrees.
func GraftHybridNodes(parentSnap *protocol.UISnapshot, sources ...HybridSource) (*protocol.UISnapshot, error) {
	if parentSnap == nil {
		return nil, errors.New("missing parent snapshot")
	}
	out := *parentSnap
	out.Nodes = cloneTree(out.Nodes)
	out.Changes = slices.Clone(out.Changes)
	next := 0
	reserve := func(n *protocol.UINode) {
		if suffix, ok := strings.CutPrefix(n.Ref, "@e"); ok {
			if id, err := strconv.Atoi(suffix); err == nil {
				next = max(next, id)
			}
		}
	}
	if out.SystemModal != nil {
		modal := *out.SystemModal
		modal.Actions = cloneTree(modal.Actions)
		walk(modal.Actions, reserve)
		out.SystemModal = &modal
	}
	native := 0
	walk(out.Nodes, func(n *protocol.UINode) { reserve(n); native++ })
	out.ReturnedNodes = native
	out.TotalNodes = max(native, out.TotalNodes)
	for _, src := range sources {
		var host *protocol.UINode
		walk(out.Nodes, func(n *protocol.UINode) {
			if host != nil || (src.WindowID != "" && n.WindowID != "" && src.WindowID != n.WindowID) {
				return
			}
			if src.HostRef != "" {
				if n.Ref == src.HostRef {
					host = n
				}
				return
			}
			role := strings.ToLower(strings.ReplaceAll(n.Role, " ", ""))
			if src.Kind != "" && strings.Contains(role, strings.ToLower(src.Kind)) {
				host = n
			}
		})
		target := &out.Nodes
		window, parent := src.WindowID, ""
		dx, dy := 0, 0
		if host != nil {
			target = &host.Children
			if host.WindowID != "" {
				window = host.WindowID
			}
			parent = host.Ref
			dx, dy = host.Bounds.X-src.Origin.X, host.Bounds.Y-src.Origin.Y
		} else if src.HostRef != "" {
			return nil, fmt.Errorf("hybrid host %q not found", src.HostRef)
		}
		if window == "" {
			window = out.FocusedWindow
		}
		children := cloneTree(src.Nodes)
		var assign func([]protocol.UINode, string)
		assign = func(nodes []protocol.UINode, parent string) {
			for i := range nodes {
				n := &nodes[i]
				next++
				n.HybridSource = src.Kind
				n.Ref = "@e" + strconv.Itoa(next)
				n.ParentItem = parent
				n.WindowID = window
				n.SubtreeRevision = out.Revision
				n.Bounds.X += dx
				n.Bounds.Y += dy
				out.TotalNodes++
				out.ReturnedNodes++
				assign(n.Children, n.Ref)
			}
		}
		assign(children, parent)
		*target = append(*target, children...)
	}
	return &out, nil
}
