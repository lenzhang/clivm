package guestui

import (
	"bytes"
	"image"
	"testing"
	"time"
)

func TestGestureAndLayout(t *testing.T) {
	for profile, size := range map[string]image.Point{"desktop": image.Pt(1024, 640), "mobile": image.Pt(432, 864)} {
		t.Run(profile, func(t *testing.T) {
			l, err := New(profile, State{})
			if err != nil {
				t.Fatal(err)
			}
			find := func(id string) Node {
				t.Helper()
				for _, n := range l.Nodes() {
					if n.ID == id {
						return n
					}
				}
				t.Fatalf("missing %s", id)
				return Node{}
			}
			tap := func(id string) {
				t.Helper()
				if err := l.Pointer("tap", center(find(id).Bounds)); err != nil {
					t.Fatal(err)
				}
			}
			for _, n := range l.Nodes() {
				if n.Bounds.Empty() || !n.Bounds.In(image.Rectangle{Max: size}) {
					t.Fatal(n)
				}
			}
			if l.Size() != size || l.Tap("item_12") == nil {
				t.Fatal("unexpected initial viewport")
			}
			tap("btn_inc1")
			tap("btn_inc5")
			if l.Counter != 6 {
				t.Fatal(l.Counter)
			}
			if err := l.Type("task one"); err != nil {
				t.Fatal(err)
			}
			l.Tick()
			if !find("input_task").Focused || l.typed != 3 {
				t.Fatal("typing animation")
			}
			tap("btn_submit")
			if err := l.Type("task two"); err != nil {
				t.Fatal(err)
			}
			if err := l.Key("Enter"); err != nil {
				t.Fatal(err)
			}
			if l.Draft != "" || find("tv_tasks_summary").Label != "Tasks: 2 (Latest: task two)" {
				t.Fatal(l)
			}
			tap("switch_dark")
			tap("switch_sync")
			b := find("scroll_list").Bounds
			from, to := center(b), center(b)
			from.Y, to.Y = b.Max.Y-5, b.Min.Y+5
			if err := l.Swipe(from, to); err != nil {
				t.Fatal(err)
			}
			prev := l.Render("guest", "kernel", time.Time{}, 1)
			for range 6 {
				before := l.scroll()
				l.Tick()
				img := l.Render("guest", "kernel", time.Time{}, 1)
				if l.scroll() <= before || bytes.Equal(img.Pix, prev.Pix) || img.Bounds().Size() != size {
					t.Fatal("stalled animation")
				}
				prev = img
			}
			if l.pointer() != to || l.scroll() != 10 || l.Tap("item_01") == nil {
				t.Fatal("scroll end")
			}
			tap("item_12")
			tap("btn_inspector")
			if !l.Modal || l.Tap("btn_zero") == nil || find("inspector_theme").Value != "Dark" || find("inspector_selected").Value != "Item #12" || !l.Sync {
				t.Fatal(l)
			}
			for range 6 {
				l.Tick()
			}
			if bytes.Equal(prev.Pix, l.Render("guest", "kernel", time.Time{}, 1).Pix) {
				t.Fatal("missing modal")
			}
			tap("btn_close_inspector")
			for _, key := range []string{"Escape", "Back"} {
				tap("btn_inspector")
				if err := l.Key(key); err != nil || l.Modal {
					t.Fatal(key)
				}
			}
			tap("btn_zero")
			if l.Counter != 0 {
				t.Fatal("zero")
			}
			for _, kind := range []string{"pointer_down", "pointer_move", "pointer_up"} {
				at := from
				if kind == "pointer_down" {
					at = to
				}
				if err := l.Pointer(kind, at); err != nil {
					t.Fatal(err)
				}
			}
			find("item_01")
		})
	}
}

func TestPrintableASCII(t *testing.T) {
	for r := '!'; r <= '~'; r++ {
		if font[r] == [16]byte{} {
			t.Errorf("missing glyph %q", r)
		}
	}
	for _, r := range "CO0" {
		glyph := font[r]
		for _, row := range glyph[2:14] {
			if row == 0 {
				t.Errorf("gap in %q", r)
			}
		}
	}
}
