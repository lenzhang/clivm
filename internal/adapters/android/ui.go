package android

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"strconv"
	"strings"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

func bounds(s string) (p.Rect, bool) {
	var v [4]int
	for i, sep := range []string{",", "][", ",", "]"} {
		if i == 0 {
			if !strings.HasPrefix(s, "[") {
				return p.Rect{}, false
			}
			s = s[1:]
		}
		part, rest, ok := strings.Cut(s, sep)
		if !ok {
			return p.Rect{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return p.Rect{}, false
		}
		v[i], s = n, rest
	}
	b := p.Rect{X: v[0], Y: v[1], W: v[2] - v[0], H: v[3] - v[1]}
	return b, s == "" && b.W > 0 && b.H > 0
}

// ParseUI streams the dump, dropping invisible and layout-only wrappers.
// Assign refs before filtering so a filtered query can be replayed.
func ParseUI(data []byte, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	start := bytes.Index(data, []byte("<hierarchy"))
	if start < 0 {
		return nil, errors.New("missing hierarchy")
	}
	// uiautomator writes diagnostics and the output filename around the XML.
	// Neither should change the revision of an otherwise identical tree.
	data = data[start:]
	const end = "</hierarchy>"
	if i := bytes.Index(data, []byte(end)); i >= 0 {
		data = data[:i+len(end)]
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	hash := fnv.New64a()
	hash.Write(data)
	s := &p.UISnapshot{Epoch: epoch, Revision: hash.Sum64()}
	var parents []string
	for {
		token, err := d.Token()
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
		switch tag := token.(type) {
		case xml.EndElement:
			if tag.Name.Local == "hierarchy" {
				s.ReturnedNodes = len(s.Nodes)
				return s, nil
			}
			if tag.Name.Local == "node" {
				parents = parents[:len(parents)-1]
			}
		case xml.StartElement:
			if tag.Name.Local != "node" {
				continue
			}
			var n p.UINode
			var desc, class string
			var hidden, checkable, checked bool
			if len(parents) > 0 {
				n.ParentItem = parents[len(parents)-1]
			}
			for _, attr := range tag.Attr {
				v := attr.Value
				switch attr.Name.Local {
				case "class":
					class = v
				case "text":
					n.Name = v
				case "content-desc":
					desc = v
				case "resource-id":
					n.TestID = v
				case "package":
					n.WindowID = v
				case "enabled":
					n.Enabled = v == "true"
				case "focused":
					n.Focused = v == "true"
				case "visible-to-user":
					hidden = v == "false"
				case "checked":
					checked = v == "true"
				case "checkable":
					checkable = v == "true"
				case "clickable", "long-clickable", "scrollable":
					n.Interactive = n.Interactive || v == "true"
				case "bounds":
					if b, ok := bounds(v); ok {
						n.Bounds = b
					}
				}
			}
			if hidden {
				if err := d.Skip(); err != nil {
					return nil, err
				}
				continue
			}
			if n.Name == "" {
				n.Name = desc
			}
			parent := n.ParentItem
			if n.TestID != "" {
				parent = n.TestID
			}
			if n.Name != "" {
				parent = n.Name
			}
			parents = append(parents, parent)
			switch {
			case checkable || strings.HasSuffix(class, "Switch") || strings.HasSuffix(class, "ToggleButton") || strings.HasSuffix(class, "CheckBox"):
				n.Role = "switch"
				if strings.HasSuffix(class, "CheckBox") {
					n.Role = "checkbox"
				}
				n.Interactive = true
				n.Value = "off"
				if checked {
					n.Value = "on"
				}
			case strings.HasSuffix(class, "EditText"):
				n.Role = "textbox"
				n.Value = n.Name
				n.Interactive = true
			case strings.HasSuffix(class, "Button") || n.Interactive:
				n.Role = "button"
			default:
				n.Role = "text"
			}
			if n.Bounds.W == 0 || !n.Interactive && n.Name == "" {
				continue
			}
			s.TotalNodes++
			n.Ref = "@e" + strconv.Itoa(s.TotalNodes)
			hash.Reset()
			fmt.Fprint(hash, n)
			n.SubtreeRevision = hash.Sum64()
			if n.Focused || s.FocusedWindow == "" {
				s.FocusedWindow = n.WindowID
			}
			if q.SinceRev == s.Revision || q.Interactive && !n.Interactive || q.WithinRef != "" && q.WithinRef != n.ParentItem && q.WithinRef != n.Ref || !strings.Contains(strings.ToLower(n.Name), strings.ToLower(q.FindText)) {
				continue
			}
			if q.TokenBudget > 0 && (len(s.Nodes)+1)*32 > q.TokenBudget {
				s.Truncated = true
				continue
			}
			s.Nodes = append(s.Nodes, n)
		}
	}
}

func (a *Adapter) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	if err := ValidateEmulatorSerial(a.Serial); err != nil {
		return nil, err
	}
	a.fast.mu.Lock()
	defer a.fast.mu.Unlock()
	if data := a.fastDump(ctx); data != nil {
		if tree, err := ParseUI(data, epoch, q); err == nil {
			return tree, nil
		}
		if a.fast.key != "" {
			a.fast.request(ctx, "POST", "/release")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tree, ttyErr := a.legacyDump(ctx, epoch, q, "uiautomator", "dump", "--compressed", "/dev/tty")
	if ttyErr == nil {
		return tree, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Some builds cannot write /dev/tty. A fresh file also prevents an idle
	// timeout (which can exit successfully) from returning a previous dump.
	const script = `dump=$(mktemp /sdcard/window_dump.XXXXXXXXXX) || exit 1
trap 'rm "$dump"' EXIT
uiautomator dump --compressed "$dump" && cat "$dump"`
	tree, err := a.legacyDump(ctx, epoch, q, "sh", "-c", script)
	if err != nil {
		return nil, fmt.Errorf("uiautomator /dev/tty: %w; file: %w", ttyErr, err)
	}
	return tree, nil
}

func (a *Adapter) legacyDump(ctx context.Context, epoch uint64, q p.UIQuery, args ...string) (*p.UISnapshot, error) {
	data, err := a.adb(ctx, append([]string{"exec-out"}, args...)...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	tree, err := ParseUI(data, epoch, q)
	if err != nil {
		// Preserve recognizable command failures without logging widget text.
		line, _, _ := strings.Cut(string(bytes.TrimSpace(data)), "\n")
		if line == "Killed" || strings.HasPrefix(line, "ERROR:") {
			return nil, fmt.Errorf("%.160s: %w", line, err)
		}
	}
	return tree, err
}

func matchesID(want, actual string) bool {
	_, short, ok := strings.Cut(actual, ":id/")
	return want == actual || ok && want == short
}

func keyArgument(key string) string {
	switch strings.ToLower(key) {
	case "back", "escape":
		return "4"
	case "enter":
		return "66"
	case "tab":
		return "61"
	case "delete", "backspace":
		return "67"
	default:
		// adb shell joins arguments into a single guest shell command.
		return quote(key)
	}
}

// HasTarget tells whether the selector names an element at all.
func HasTarget(t p.Selector) bool {
	return t.Ref != "" || t.Name != "" || t.TestID != "" || t.Role != "" || t.Fingerprint != nil
}

// Locate returns the center of the one element that t selects, or why an
// action must not go ahead.
func Locate(s *p.UISnapshot, t p.Selector) (*p.Rect, p.ExecutionStatus) {
	var center *p.Rect
	for _, n := range s.Nodes {
		if t.Ref != "" && t.Ref != n.Ref || t.Name != "" && t.Name != n.Name || t.Role != "" && t.Role != n.Role || t.TestID != "" && !matchesID(t.TestID, n.TestID) || t.Within != nil && !matchesID(t.Within.TestID, n.ParentItem) {
			continue
		}
		if f := t.Fingerprint; f != nil && (f.Role != "" && f.Role != n.Role || f.Label != "" && f.Label != n.Name || f.TestID != "" && !matchesID(f.TestID, n.TestID) || f.ParentItem != "" && f.ParentItem != n.ParentItem) {
			continue
		}
		if !n.Enabled {
			return nil, p.ExecBlocked
		}
		if center != nil {
			return nil, p.ExecAmbiguousTarget
		}
		center = &p.Rect{X: n.Bounds.X + n.Bounds.W/2, Y: n.Bounds.Y + n.Bounds.H/2}
	}
	if center == nil {
		return nil, p.ExecStaleRef
	}
	return center, ""
}

func (a *Adapter) PerformAction(ctx context.Context, epoch uint64, r p.ActionRequest) (p.ExecutionReport, error) {
	start := time.Now()
	report := p.ExecutionReport{Status: p.ExecFailed, InputMethod: p.InputPhysical}
	if err := ValidateEmulatorSerial(a.Serial); err != nil {
		return report, err
	}
	if r.Epoch != 0 && r.Epoch != epoch {
		report.Status = p.ExecStaleRef
		return report, nil
	}
	from := r.From
	if HasTarget(r.Target) {
		s, err := a.InspectUI(ctx, epoch, p.UIQuery{})
		if err != nil {
			return report, err
		}
		center, status := Locate(s, r.Target)
		if center == nil {
			report.Status = status
			return report, nil
		}
		if from == nil || (r.Kind != p.ActionSwipe && r.Kind != p.ActionScroll) {
			from = center
		}
	}
	input := func(args ...string) error {
		_, err := a.adb(ctx, append([]string{"shell", "input"}, args...)...)
		return err
	}
	var err error
	switch {
	case r.Kind == p.ActionTap && from != nil:
		err = a.tap(ctx, from.X, from.Y)
	case r.Kind == p.ActionType:
		if from != nil {
			err = a.tap(ctx, from.X, from.Y)
			if err == nil {
				select {
				case <-time.After(120 * time.Millisecond):
				case <-ctx.Done():
					err = ctx.Err()
				}
			}
		}
		if err == nil {
			err = input("text", quote(strings.ReplaceAll(r.Text, " ", "%s")))
		}
	case (r.Kind == p.ActionSwipe || r.Kind == p.ActionScroll) && from != nil && r.To != nil:
		err = input("swipe", strconv.Itoa(from.X), strconv.Itoa(from.Y), strconv.Itoa(r.To.X), strconv.Itoa(r.To.Y), "350")
	case r.Kind == p.ActionKey:
		err = input("keyevent", keyArgument(r.Key))
	default:
		return report, errors.ErrUnsupported
	}
	report.DurationMS = time.Since(start).Milliseconds()
	if err == nil {
		report.Status = p.ExecApplied
	} else {
		report.Error = err.Error()
	}
	return report, err
}

func (a *Adapter) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	r, err := RemoteAction(&a.gesture, ev)
	if err != nil || r == nil {
		return err
	}
	_, err = a.PerformAction(ctx, 0, *r)
	return err
}

// RemoteAction turns an event of a share viewer into an action for a device
// that takes whole gestures. It returns nil for one that is only a part.
func RemoteAction(gesture *adapters.Gesture, ev p.RemoteInputEvent) (*p.ActionRequest, error) {
	r := &p.ActionRequest{From: &p.Rect{X: ev.X, Y: ev.Y}}
	switch ev.Kind {
	case "pointer_up", "tap":
		r.Kind = p.ActionTap
		if x, y, drag := gesture.Pointer(ev); drag {
			r.Kind, r.From, r.To = p.ActionSwipe, &p.Rect{X: x, Y: y}, &p.Rect{X: ev.X, Y: ev.Y}
		}
	case "text":
		r.Kind = p.ActionType
		r.Text = ev.Text
		r.From = nil
	case "key":
		r.Kind = p.ActionKey
		r.Key = ev.Key
	case "wheel":
		r.Kind = p.ActionSwipe
		r.To = &p.Rect{X: ev.X - ev.DeltaX, Y: ev.Y - ev.DeltaY}
	case "pointer_down":
		gesture.Pointer(ev)
		return nil, nil
	case "pointer_move":
		return nil, nil
	default:
		return nil, errors.ErrUnsupported
	}
	return r, nil
}
