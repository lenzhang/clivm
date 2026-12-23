package apple

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

const fakeTree = `{"type":"describe_ui_result","ok":true,"tree":{"role":"AXApplication","label":"Lab","enabled":true,"nodeId":"ax1:u:7:a:b","frame":{"x":0,"y":0,"width":400,"height":800},
"screen":{"width":400,"height":800,"orientation":"portrait","target":{"pixelSize":{"width":1200,"height":2400}}},"children":[
{"role":"AXStaticText","label":"9:41","enabled":true,"nodeId":"ax1:u:3:a:c","frame":{"x":50,"y":22.3,"width":37,"height":20.3}},
{"role":"AXButton","label":"Send","identifier":"lab.send","enabled":true,"nodeId":"ax1:u:7:a:d","frame":{"x":20,"y":100,"width":100,"height":40}},
{"role":"AXTextField","label":"Task","identifier":"input","value":"Draft","focused":FOCUSED,"enabled":true,"nodeId":"ax1:u:7:a:e","frame":{"x":20,"y":200,"width":200,"height":40}},
{"role":"AXCheckBox","subrole":"AXSwitch","label":"Dark","identifier":"dark","value":"0","enabled":false,"nodeId":"ax1:u:7:a:f","frame":{"x":300,"y":200,"width":60,"height":30}},
{"role":"AXScrollArea","identifier":"list","enabled":true,"nodeId":"ax1:u:7:a:g","frame":{"x":0,"y":300,"width":400,"height":500},"children":[
{"role":"AXButton","label":"Gone","enabled":true,"nodeId":"ax1:u:7:a:h","frame":{"x":0,"y":230,"width":400,"height":60}},
{"role":"AXButton","label":"Half","enabled":true,"nodeId":"ax1:u:7:a:i","frame":{"x":0,"y":270,"width":400,"height":60}}]}]}}`

// TestFakeBaguette is not a test. fakeBaguette runs it as the command.
func TestFakeBaguette(t *testing.T) {
	log := os.Getenv("FAKE_BAGUETTE")
	if log == "" {
		t.Skip("run by the other tests")
	}
	defer os.Exit(0)
	args := os.Args[slices.Index(os.Args, "--")+1:]
	note := func(s string) {
		f, _ := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		fmt.Fprintln(f, s)
		f.Close()
	}
	note(strings.Join(args, " "))
	if args[0] == "stream" {
		fmt.Print("HTTP/1.1 200 OK\r\nContent-Type: multipart/x-mixed-replace; boundary=frame\r\n\r\n")
		for n := range 3 {
			img := image.NewRGBA(image.Rect(0, 0, 64, 128))
			for i := range img.Pix {
				img.Pix[i] = 255
			}
			if n == 2 {
				for y := range 32 {
					for x := range 32 {
						img.Set(x, y, color.Black)
					}
				}
			}
			var b bytes.Buffer
			jpeg.Encode(&b, img, nil)
			fmt.Printf("--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n%s\r\n", b.Len(), b.Bytes())
			time.Sleep(300 * time.Millisecond)
		}
		io.Copy(io.Discard, os.Stdin)
		return
	}
	focused := "false"
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var m map[string]any
		json.Unmarshal(in.Bytes(), &m)
		if m["type"] != "describe_ui" {
			note(in.Text())
		}
		switch {
		case m["type"] == "describe_ui":
			fmt.Println(strings.ReplaceAll(strings.ReplaceAll(fakeTree, "\n", ""), "FOCUSED", focused))
			continue
		case m["type"] == "paste" && m["text"] == "refuse":
			fmt.Println(`{"ok":false,"error":"no pasteboard"}`)
			continue
		case m["type"] == "paste" && m["text"] == "hub":
			fmt.Fprintln(os.Stderr, "[baguette] Device Hub has attached to this simulator, which shadows the input surface")
			time.Sleep(100 * time.Millisecond)
		case m["type"] == "paste" && m["text"] == "die":
			fmt.Fprintln(os.Stderr, "lost the simulator")
			os.Exit(3)
		case m["type"] == "paste":
			time.Sleep(200 * time.Millisecond)
		case m["type"] == "tap":
			focused = "true"
		}
		fmt.Println(`{"ok":true}`)
	}
}

// fakeBaguette returns a command and a function that reads what it was sent.
func fakeBaguette(t *testing.T) (string, func() []string) {
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "baguette"), filepath.Join(dir, "log")
	script := fmt.Sprintf("#!/bin/sh\nFAKE_BAGUETTE='%s' exec '%s' -test.run '^TestFakeBaguette$' -- \"$@\"\n", log, os.Args[0])
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return bin, func() []string {
		data, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func TestBaguetteTree(t *testing.T) {
	bin, _ := fakeBaguette(t)
	s := Simulator{UDID: "SIM", AppID: "app", Baguette: NewBaguette(bin, "SIM")}
	defer s.Baguette.Close()
	tree, err := s.InspectUI(t.Context(), 1, p.UIQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range tree.Nodes {
		got = append(got, fmt.Sprint(n.Ref, " ", n.Role, " ", n.Name, " ", n.Value, " ", n.Bounds, " ", n.Interactive, n.Enabled))
	}
	// Neither the clock nor the row that is scrolled away, and only the
	// visible part of the row at the edge.
	want := []string{
		"@e1 button Send  {20 100 100 40} true true",
		"@e2 textbox Task Draft {20 200 200 40} true true",
		"@e3 switch Dark 0 {300 200 60 30} true false",
		"@e4 scrollview list  {0 300 400 500} true true",
		"@e5 button Half  {0 300 400 30} true true",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
	again, err := s.InspectUI(t.Context(), 1, p.UIQuery{SinceRev: tree.Revision})
	if err != nil || again.Revision != tree.Revision || len(again.Nodes) != 0 {
		t.Fatal(again, err)
	}
	if c := s.Capabilities(t.Context())["ui.interact"]; c.Status != p.CapAvailable || c.Source != "baguette" {
		t.Fatal(c)
	}
}

func TestBaguetteActions(t *testing.T) {
	bin, sent := fakeBaguette(t)
	s := Simulator{UDID: "SIM", AppID: "app", Baguette: NewBaguette(bin, "SIM")}
	defer s.Baguette.Close()
	const size = `"width":400`
	for _, tc := range []struct {
		r      p.ActionRequest
		status p.ExecutionStatus
		sent   []string
	}{
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "lab.send"}}, p.ExecApplied,
			[]string{"input --udid SIM", `{"height":800,"type":"tap",` + size + `,"x":70,"y":120}`}},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Half"}}, p.ExecApplied, []string{`{"height":800,"type":"tap",` + size + `,"x":200,"y":315}`}},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Dark"}}, p.ExecBlocked, []string{""}},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Gone"}}, p.ExecStaleRef, []string{""}},
		{p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "input"}, Text: "Abc 1! 你好"}, p.ExecApplied,
			[]string{`{"height":800,"type":"tap",` + size + `,"x":120,"y":220}`, `{"text":"Abc 1! 你好","type":"paste"}`}},
		{p.ActionRequest{Kind: p.ActionScroll, From: &p.Rect{X: 200, Y: 700}, To: &p.Rect{X: 200, Y: 400}}, p.ExecApplied,
			[]string{`{"duration":0.35,"endX":200,"endY":400,"height":800,"startX":200,"startY":700,"type":"swipe",` + size + `}`}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "enter"}, p.ExecApplied, []string{`{"code":"Enter","duration":0.02,"type":"key"}`}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "home"}, p.ExecApplied, []string{`{"button":"home","type":"button"}`}},
	} {
		report, err := s.PerformAction(t.Context(), 0, tc.r)
		if err != nil || report.Status != tc.status || report.InputMethod != p.InputPhysical {
			t.Fatal(tc.r, report, err)
		}
		if got := sent(); !slices.Equal(got, tc.sent) {
			t.Fatalf("%v sent %q", tc.r, got)
		}
	}
	if _, err := s.PerformAction(t.Context(), 0, p.ActionRequest{Kind: p.ActionKey, Key: "F13"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestBaguetteFailures(t *testing.T) {
	bin, sent := fakeBaguette(t)
	b := NewBaguette(bin, "SIM")
	defer b.Close()
	if err := b.paste(t.Context(), "refuse"); err == nil || !strings.Contains(err.Error(), "no pasteboard") {
		t.Fatal(err)
	}
	// The guest may have got a message that ended the process, so it is
	// not sent twice. The next one starts a new process.
	if err := b.paste(t.Context(), "die"); err == nil || !strings.Contains(err.Error(), "lost the simulator") {
		t.Fatal(err)
	}
	if err := b.paste(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	want := []string{"input --udid SIM", `{"text":"refuse","type":"paste"}`, `{"text":"die","type":"paste"}`, "input --udid SIM", `{"text":"a","type":"paste"}`}
	if got := sent(); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	if err := b.paste(t.Context(), "hub"); err == nil || !strings.Contains(err.Error(), "Device Hub") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := b.paste(ctx, "slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := (&Baguette{Bin: filepath.Join(t.TempDir(), "none"), turn: make(chan struct{}, 1)}).paste(t.Context(), "a"); err == nil {
		t.Fatal("started a missing command")
	}
	s := Simulator{UDID: "SIM"}
	if _, err := s.InspectUI(t.Context(), 1, p.UIQuery{}); err == nil || !strings.Contains(err.Error(), "brew install baguette") {
		t.Fatal(err)
	}
	if _, err := s.OpenLive(t.Context()); !errors.Is(err, adapters.ErrNoLiveScreen) {
		t.Fatal(err)
	}
}

// Listing devices of other kinds is what baguette does whenever it starts.
func TestBaguetteStartsNoDeviceTools(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the restriction is macOS's")
	}
	dir := t.TempDir()
	mark := filepath.Join(dir, "ran")
	script := "#!/bin/sh\n"
	for _, tool := range []string{"adb", "emulator", "fastboot", "devicectl", "simctl"} {
		os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\necho "+tool+" >>'"+mark+"'\n"), 0700)
		script += "'" + filepath.Join(dir, tool) + "' devices\n"
	}
	bin := filepath.Join(dir, "baguette")
	if err := os.WriteFile(bin, []byte(script+"exit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := NewBaguette(bin, "SIM").command("input").CombinedOutput()
	if ran, _ := os.ReadFile(mark); err != nil || string(ran) != "simctl\n" {
		t.Fatalf("ran %q: %v %s", ran, err, out)
	}
}

func TestBaguetteLive(t *testing.T) {
	bin, sent := fakeBaguette(t)
	s := Simulator{UDID: "SIM", Baguette: NewBaguette(bin, "SIM")}
	defer s.Baguette.Close()
	live, err := s.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	f, err := live.NextFrame(t.Context())
	if err != nil || f.Dirty != image.Rect(0, 0, 64, 128) || f.Width != 1200 || f.Height != 2400 || f.Scale != 3 {
		t.Fatal(f, err)
	}
	// The second picture is the same and is not reported.
	if f, err = live.NextFrame(t.Context()); err != nil || f.Dirty.Empty() || f.Dirty.Max.X > 48 || f.Dirty.Max.Y > 48 {
		t.Fatal(f, err)
	}
	sent()
	send := func(evs ...p.RemoteInputEvent) {
		t.Helper()
		for _, ev := range evs {
			if err := live.Input(t.Context(), ev); err != nil {
				t.Fatal(ev, err)
			}
		}
	}
	send(p.RemoteInputEvent{Kind: "pointer_move", X: 9, Y: 9}, p.RemoteInputEvent{Kind: "pointer_down", X: 300, Y: 600},
		p.RemoteInputEvent{Kind: "pointer_move", X: 330, Y: 630}, p.RemoteInputEvent{Kind: "pointer_up", X: 360, Y: 660})
	for _, c := range "hello" {
		send(p.RemoteInputEvent{Kind: "text", Text: string(c)})
	}
	send(p.RemoteInputEvent{Kind: "key", Key: "Enter"}, p.RemoteInputEvent{Kind: "wheel", X: 600, Y: 1200, DeltaY: 3000}, p.RemoteInputEvent{Kind: "pointer_down", X: 3, Y: 3})
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	const size = `"height":800,"type":"touch1-%s","width":400,"x":%d,"y":%d}`
	want := []string{"input --udid SIM", fmt.Sprintf("{"+size, "down", 100, 200), fmt.Sprintf("{"+size, "move", 110, 210), fmt.Sprintf("{"+size, "up", 120, 220),
		"hello", `{"code":"Enter","duration":0.02,"type":"key"}`,
		`{"duration":0.15,"endX":200,"endY":1,"height":800,"startX":200,"startY":400,"type":"swipe","width":400}`,
		fmt.Sprintf("{"+size, "down", 1, 1), fmt.Sprintf("{"+size, "up", 1, 1)}
	// How many letters go into one paste depends on timing.
	var got []string
	typed := -1
	for _, line := range sent() {
		var m struct{ Type, Text string }
		if json.Unmarshal([]byte(line), &m); m.Type != "paste" {
			got = append(got, line)
		} else if typed < 0 {
			typed, got = len(got), append(got, m.Text)
		} else {
			got[typed] += m.Text
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sent\n%s", strings.Join(got, "\n"))
	}
	if _, err := live.NextFrame(t.Context()); err == nil {
		t.Fatal("picture from a closed channel")
	}
}
