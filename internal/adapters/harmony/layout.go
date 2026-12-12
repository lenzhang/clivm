package harmony

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"clivm/internal/protocol"
)

type layout struct {
	Attributes map[string]any `json:"attributes"`
	Children   []layout       `json:"children"`
}

var boundsPattern = regexp.MustCompile(`^\[(-?\d+),(-?\d+)\]\[(-?\d+),(-?\d+)\]$`)

func bounds(text string) protocol.Rect {
	m := boundsPattern.FindStringSubmatch(strings.ReplaceAll(text, " ", ""))
	if m == nil {
		return protocol.Rect{}
	}
	var v [4]int
	for i, s := range m[1:] {
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return protocol.Rect{}
		}
		v[i] = int(n)
	}
	if v[2] <= v[0] || v[3] <= v[1] {
		return protocol.Rect{}
	}
	return protocol.Rect{X: v[0], Y: v[1], W: v[2] - v[0], H: v[3] - v[1]}
}

func Fingerprint(n protocol.UINode) protocol.NodeFingerprint {
	return protocol.NodeFingerprint{Role: n.Role, Label: n.Name, TestID: n.TestID, ParentItem: n.ParentItem}
}

func ParseLayout(data []byte, epoch, revision uint64) (*protocol.UISnapshot, error) {
	return parseLayout(data, epoch, revision, 0)
}

func parseLayout(data []byte, epoch, revision, base uint64) (*protocol.UISnapshot, error) {
	var root layout
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	if root.Attributes == nil && len(root.Children) == 0 {
		return nil, errors.New("missing layout hierarchy")
	}
	s := &protocol.UISnapshot{Epoch: epoch, Revision: revision}
	var visit func(layout, string, string) []protocol.UINode
	visit = func(l layout, parent, window string) []protocol.UINode {
		s.TotalNodes++
		attr := func(key string) string {
			if v := l.Attributes[key]; v != nil {
				return fmt.Sprint(v)
			}
			return ""
		}
		yes := func(key string) bool { return attr(key) == "true" || attr(key) == "1" }
		if w := attr("windowId"); w != "" {
			window = w
		}
		if yes("focused") {
			s.FocusedWindow = window
		}
		n := protocol.UINode{
			WindowID:        window,
			SubtreeRevision: revision,
			Role:            attr("type"),
			Name:            attr("text"),
			TestID:          attr("id"),
			ParentItem:      parent,
			Bounds:          bounds(attr("bounds")),
			Focused:         yes("focused"),
			Enabled:         attr("enabled") == "" || yes("enabled"),
		}
		if n.Name == "" {
			n.Name = attr("description")
		}
		n.Interactive = yes("clickable") || yes("longClickable") || yes("scrollable") || yes("checkable") || n.Role == "TextInput" || n.Role == "TextArea"
		keep := n.Interactive || n.Focused || n.TestID != "" || n.Name != ""
		if keep {
			s.ReturnedNodes++
			n.Ref = fmt.Sprintf("@e%d", base+uint64(s.ReturnedNodes))
			if n.TestID != "" {
				parent = n.TestID
			} else if n.Name != "" {
				parent = n.Name
			}
		}
		for _, child := range l.Children {
			n.Children = append(n.Children, visit(child, parent, window)...)
		}
		if !keep {
			return n.Children
		}
		return []protocol.UINode{n}
	}
	s.Nodes = visit(root, "", "")
	return s, nil
}

func selectNodes(nodes []protocol.UINode, t protocol.Selector) []protocol.UINode {
	var found []protocol.UINode
	for _, n := range nodes {
		if (t.Ref == "" || t.Ref == n.Ref) &&
			(t.Role == "" || t.Role == n.Role) &&
			(t.Name == "" || t.Name == n.Name) &&
			(t.TestID == "" || t.TestID == n.TestID) &&
			(t.Fingerprint == nil || *t.Fingerprint == Fingerprint(n)) {
			found = append(found, n)
		}
		found = append(found, selectNodes(n.Children, t)...)
	}
	return found
}

func filter(s *protocol.UISnapshot, q protocol.UIQuery) {
	if q.WithinRef != "" {
		s.Nodes = selectNodes(s.Nodes, protocol.Selector{Ref: q.WithinRef})
	}
	s.ReturnedNodes = 0
	var visit func([]protocol.UINode) []protocol.UINode
	visit = func(nodes []protocol.UINode) []protocol.UINode {
		var out []protocol.UINode
		for _, n := range nodes {
			if q.TokenBudget > 0 && s.ReturnedNodes >= max(1, q.TokenBudget/40) {
				s.Truncated = true
				break
			}
			if q.Interactive && !n.Interactive || !strings.Contains(strings.ToLower(n.Name), strings.ToLower(q.FindText)) {
				out = append(out, visit(n.Children)...)
				continue
			}
			s.ReturnedNodes++
			n.Children = visit(n.Children)
			out = append(out, n)
		}
		return out
	}
	s.Nodes = visit(s.Nodes)
}
