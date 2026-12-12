// Package guestui implements the headless Verify Lab application. A Lab is a
// value snapshot. Its task history is append-only and never mutated in place.
package guestui

import (
	"errors"
	"fmt"
	"image"
	"math"
	"strconv"
	"strings"
)

type State struct {
	Counter  int      `json:"counter"`
	Tasks    []string `json:"tasks"`
	Dark     bool     `json:"dark"`
	Sync     bool     `json:"sync"`
	Selected int      `json:"selected"`
}

type Lab struct {
	State
	Mobile, Focused, Modal     bool
	Draft, Last                string
	offset                     int
	scrollStart                float64
	scrollAge, sheetAge, typed int
	start, end                 image.Point
	age                        int
	dragging, pressed          bool
}

func New(profile string, state State) (Lab, error) {
	if profile != "desktop" && profile != "mobile" {
		return Lab{}, fmt.Errorf("invalid guest profile %q", profile)
	}
	l := Lab{State: state, Mobile: profile == "mobile", Last: "Ready", age: 30, scrollAge: 6, end: image.Pt(458, 186)}
	if l.Mobile {
		l.end = image.Pt(216, 180)
	}
	return l, nil
}

func (l Lab) Size() image.Point {
	if l.Mobile {
		return image.Pt(432, 864)
	}
	return image.Pt(1024, 640)
}

func (l Lab) Title() string {
	if l.Mobile {
		return "CLIVM Verify Lab • Mobile VM"
	}
	return "CLIVM Verify Lab — Desktop VM (ARM64 HVF)"
}

type Node struct {
	ID, Role, Label, Value string
	Bounds                 image.Rectangle
	Focused                bool
}

func box(x, y, w, h int) image.Rectangle   { return image.Rect(x, y, x+w, y+h) }
func center(b image.Rectangle) image.Point { return b.Min.Add(b.Max).Div(2) }
func text(id, label, value string, b image.Rectangle) Node {
	return Node{id, "text", label, value, b, false}
}
func button(id, label string, b image.Rectangle) Node { return Node{id, "button", label, "", b, false} }
func item(i int) string                               { return fmt.Sprintf("Item #%02d", i) }
func (l Lab) selected() string {
	if l.Selected == 0 {
		return "None"
	}
	return item(l.Selected)
}
func on(b bool) string {
	if b {
		return "ON"
	}
	return "OFF"
}
func (l Lab) summary() string {
	if len(l.Tasks) == 0 {
		return "Tasks: 0"
	}
	return fmt.Sprintf("Tasks: %d (Latest: %s)", len(l.Tasks), l.Tasks[len(l.Tasks)-1])
}

type layout struct{ counter, form, settings, list, view, modal image.Rectangle }

func (l Lab) banner() image.Rectangle {
	if l.Mobile {
		return box(16, 95, 400, 36)
	}
	return box(58, 93, 908, 41)
}

func (l Lab) layout() layout {
	if l.Mobile {
		return layout{box(16, 141, 400, 113), box(16, 264, 400, 130), box(16, 404, 400, 111), box(16, 525, 400, 303), box(28, 570, 376, 216), box(8, 470, 416, 410)}
	}
	return layout{box(58, 148, 456, 124), box(58, 286, 456, 145), box(58, 445, 456, 134), box(530, 148, 436, 431), box(546, 211, 404, 312), box(292, 135, 440, 370)}
}

// Controls, hit-testing and painting share a single layout. Only the settled
// destination rows are addressable while the visual scroll catches up.
func (l Lab) controls() []Node {
	g := l.layout()
	b := g.counter.Inset(18)
	y := b.Max.Y - 42
	field := box(g.form.Min.X+18, g.form.Min.Y+48, g.form.Dx()-164, 42)
	switches := g.settings.Min.Add(image.Pt(18, 49))
	inspector := box(g.settings.Max.X-165, switches.Y-3, 147, 48)
	if l.Mobile {
		y += 2
		field = field.Add(image.Pt(0, -6))
		switches.Y -= 9
		inspector = box(g.settings.Max.X-160, switches.Y-6, 142, 48)
	}
	step := (b.Dx() + 10) / 3
	counter := strconv.Itoa(l.Counter)
	return []Node{
		text("tv_counter", "Counter: "+counter, counter, box(b.Min.X, b.Min.Y-6, b.Dx(), 32)),
		button("btn_inc1", "+1", box(b.Min.X, y, step-10, 42)),
		button("btn_inc5", "+5", box(b.Min.X+step, y, step-10, 42)),
		button("btn_zero", "Zero", box(b.Min.X+2*step, y, step-10, 42)),
		{"input_task", "textbox", "Task", l.Draft, field, l.Focused},
		button("btn_submit", "Add Task", box(field.Max.X+10, field.Min.Y, 118, 42)),
		text("tv_tasks_summary", l.summary(), strconv.Itoa(len(l.Tasks)), box(field.Min.X, field.Max.Y+10, b.Dx(), 20)),
		{"switch_dark", "switch", "Dark Theme", on(l.Dark), box(switches.X, switches.Y-10, 188, 34), false},
		{"switch_sync", "switch", "Auto Sync", on(l.Sync), box(switches.X, switches.Y+26, 188, 34), false},
		button("btn_inspector", "Open Inspector", inspector),
		{"scroll_list", "list", "Items", fmt.Sprintf("%d–%d / 16", l.offset+1, l.offset+6), g.view, false},
		text("tv_selected", "Selected: "+l.selected(), l.selected(), box(g.view.Min.X+4, g.view.Max.Y+7, g.view.Dx()-8, 24)),
	}
}
func (l Lab) row(i int, offset float64) Node {
	b := l.layout().view
	h := b.Dy() / 6
	return Node{fmt.Sprintf("item_%02d", i), "listitem", item(i), on(l.Selected == i), box(b.Min.X, b.Min.Y+int(math.Round((float64(i-1)-offset)*float64(h))), b.Dx()-14, h), false}
}

func (l Lab) inspector() []Node {
	b := l.layout().modal.Inset(28)
	row := func(i int) image.Rectangle { return box(b.Min.X, b.Min.Y+60+i*46, b.Dx(), 46) }
	theme := "Light"
	if l.Dark {
		theme = "Dark"
	}
	return []Node{
		text("inspector_title", "Verify Lab Inspector", "", box(b.Min.X, b.Min.Y, b.Dx(), 40)),
		text("inspector_counter", "Counter", strconv.Itoa(l.Counter), row(0)),
		text("inspector_tasks", "Tasks", strconv.Itoa(len(l.Tasks)), row(1)),
		text("inspector_theme", "Theme", theme, row(2)),
		text("inspector_selected", "Selected", l.selected(), row(3)),
		button("btn_close_inspector", "Close", box(b.Min.X, b.Min.Y+262, b.Dx(), 44)),
	}
}

func (l Lab) Nodes() []Node {
	if l.Modal {
		return l.inspector()
	}
	nodes := l.controls()
	for i := l.offset + 1; i <= l.offset+6; i++ {
		nodes = append(nodes, l.row(i, float64(l.offset)))
	}
	return append(nodes, text("tv_last_action", "Last Action: "+l.Last, l.Last, l.banner()))
}

func ease(step, frames int) float64 {
	t := float64(min(step, frames)) / float64(frames)
	return t * t * (3 - 2*t)
}
func (l Lab) scroll() float64 {
	return l.scrollStart + (float64(l.offset)-l.scrollStart)*ease(l.scrollAge, 6)
}
func (l Lab) pointer() image.Point {
	steps := 4
	if l.dragging {
		steps = 6
	}
	t := ease(l.age, steps)
	d := l.end.Sub(l.start)
	bend := math.Sin(t*math.Pi) * min(18, math.Abs(float64(d.Y))*.12)
	return l.start.Add(image.Pt(int(float64(d.X)*t+bend), int(float64(d.Y)*t)))
}
func (l *Lab) Tick() {
	l.age = min(30, l.age+1)
	l.scrollAge = min(6, l.scrollAge+1)
	l.sheetAge = min(6, l.sheetAge+1)
	l.typed = min(len([]rune(l.Draft)), l.typed+3)
}

func (l *Lab) gesture(from, to image.Point, drag bool) {
	l.start, l.end, l.age, l.dragging = from, to, 0, drag
}
func (l *Lab) Swipe(from, to image.Point) error {
	if l.Modal || !from.In(l.layout().view) {
		return errors.New("swipe must start in scroll_list")
	}
	dy := from.Y - to.Y
	if dy == 0 {
		return errors.New("expected vertical gesture")
	}
	rows := min(10, max(1, int(math.Round(math.Abs(float64(dy))*12/float64(l.layout().view.Dy())))))
	if dy < 0 {
		rows = -rows
	}
	l.scrollStart, l.scrollAge = l.scroll(), 0
	l.offset = min(10, max(0, l.offset+rows))
	l.gesture(from, to, true)
	l.Focused = false
	l.Last = fmt.Sprintf("Scroll   /   %02d - %02d of 16", l.offset+1, l.offset+6)
	return nil
}

func (l *Lab) Pointer(kind string, p image.Point) error {
	switch kind {
	case "pointer_down":
		l.pressed = true
		l.gesture(p, p, false)
	case "pointer_move":
		if !l.pressed {
			l.start = l.end
		}
		l.end, l.age, l.dragging = p, 6, l.pressed
	case "pointer_up", "tap":
		if l.pressed {
			l.pressed = false
			if l.start.In(l.layout().view) && math.Abs(float64(l.start.Y-p.Y)) > 12 {
				return l.Swipe(l.start, p)
			}
		}
		nodes := l.Nodes()
		for i := len(nodes) - 1; i >= 0; i-- {
			if p.In(nodes[i].Bounds) && nodes[i].Role != "text" {
				return l.Tap(nodes[i].ID)
			}
		}
		l.gesture(l.pointer(), p, false)
		l.Focused = false
	default:
		return errors.New("invalid pointer event")
	}
	return nil
}

func (l *Lab) Tap(id string) error {
	for _, n := range l.Nodes() {
		if n.ID != id || n.Role == "text" {
			continue
		}
		at := center(n.Bounds)
		if n.Role == "switch" {
			at.X = n.Bounds.Max.X - 22
		}
		from := l.pointer()
		if l.Mobile {
			from = at
		}
		l.gesture(from, at, false)
		l.Focused = id == "input_task"
		l.Last = n.Label
		switch id {
		case "btn_inc1":
			l.Counter++
		case "btn_inc5":
			l.Counter += 5
		case "btn_zero":
			l.Counter = 0
		case "btn_submit":
			l.submit("Added: ")
		case "switch_dark":
			l.Dark = !l.Dark
			l.Last += "  " + on(l.Dark)
		case "switch_sync":
			l.Sync = !l.Sync
			l.Last += "  " + on(l.Sync)
		case "btn_inspector":
			l.Modal, l.sheetAge = true, 0
		case "btn_close_inspector":
			l.Modal = false
			l.Last = "Inspector closed"
		default:
			if n.Role == "listitem" {
				l.Selected, _ = strconv.Atoi(strings.TrimPrefix(id, "item_"))
				l.Last = "Selected: " + n.Label
			}
		}
		return nil
	}
	return errors.New("control not visible: " + id)
}

func (l *Lab) submit(prefix string) {
	task := strings.TrimSpace(l.Draft)
	if task == "" {
		l.Last = "Enter a task first"
		return
	}
	l.Tasks = append(l.Tasks, task)
	l.Draft, l.typed = "", 0
	l.Last = prefix + task
}

func (l *Lab) Type(s string) error {
	if l.Modal || len(s)+len(l.Draft) > 512 {
		return errors.New("cannot enter task")
	}
	if !l.Focused {
		if err := l.Tap("input_task"); err != nil {
			return err
		}
	}
	l.Draft += s
	l.Last = "Typing task"
	return nil
}
func (l *Lab) Key(key string) error {
	switch strings.ToLower(key) {
	case "back", "escape", "esc":
		if l.Modal {
			l.Modal = false
			l.Last = "Inspector closed"
		} else {
			l.Focused = false
			l.Last = "Back"
		}
		return nil
	case "enter", "return":
		if l.Modal {
			return errors.New("inspector open")
		}
		l.submit("Enter: ")
		return nil
	case "backspace", "delete":
		if !l.Focused {
			return errors.New("no focused input")
		}
		r := []rune(l.Draft)
		if len(r) > 0 {
			l.Draft = string(r[:len(r)-1])
			l.typed = min(l.typed, len(r)-1)
		}
		return nil
	default:
		if len([]rune(key)) == 1 {
			return l.Type(key)
		}
		return errors.New("unknown key")
	}
}
