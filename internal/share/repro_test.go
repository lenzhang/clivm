package share

import (
	"bufio"
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"clivm/internal/client"
	p "clivm/internal/protocol"
)

func TestHumanRepro(t *testing.T) {
	relay := httptest.NewServer(NewRelayServer())
	defer relay.Close()
	f := start(t, p.ShareConfig{Mode: p.ShareInteractive, RelayURL: relay.URL}, 0)
	base := f.RelayShareURL
	request(t, base+"bad", "repro.yaml", "", "", 403)
	request(t, base+"bad", "repro/clear", "", "{}", 403)
	request(t, base, "repro.yaml", "", "", 409)
	if f.dev.calls.Load() != 0 {
		t.Fatal("repro endpoints captured frames")
	}
	btn := p.UINode{Role: "button", Name: "Submit", TestID: "btn_submit", Bounds: p.Rect{X: 100, Y: 200, W: 80, H: 44}, Enabled: true, Interactive: true}
	label := btn
	label.Bounds.W = 30
	label.Interactive = false
	container := p.UINode{Role: "list", Bounds: p.Rect{W: 400, H: 800}, Enabled: true, Interactive: true, Children: []p.UINode{btn, label}}
	f.dev.ui.Store(&p.UISnapshot{Epoch: 7, Nodes: []p.UINode{container}})
	v := watch(t, base)
	defer v.Close()
	request(t, base, "control", v.id, take, 204)
	const submit = `{"kind":"tap","x":120,"y":220}`
	f.dev.reject.Store(true)
	request(t, base, "input", v.id, submit, 502)
	f.dev.reject.Store(false)
	for _, body := range []string{submit, `{"kind":"text","text":"he"}`, `{"kind":"key","key":"l"}`, `{"kind":"text","text":"lo"}`} {
		request(t, base, "input", v.id, body, 204)
	}
	var state struct{ Steps int }
	for state.Steps < 2 {
		v.event(t, "state", &state)
	}
	res := request(t, base, "repro.yaml", "", "", 200)
	data, err := io.ReadAll(res.Body)
	if err != nil || !strings.Contains(res.Header.Get("Content-Disposition"), "bug-repro.yaml") || !bytes.Contains(data, []byte("target: {role: button, name: Submit, test_id: btn_submit}")) {
		t.Fatalf("download %s %v", data, err)
	}
	b, err := client.ParseBatch(data)
	if err != nil || !b.FailFast || len(b.Steps) != 2 || b.Steps[0].Action.From != nil || b.Steps[1].Action.Text != "hello" || !reflect.DeepEqual(b.Steps, f.RecordedSteps("s1")) {
		t.Fatalf("%s %v", data, err)
	}
	request(t, base, "repro/clear", "", "{}", 204)
	v.event(t, "state", &state)
	if state.Steps != 0 || len(f.RecordedSteps("s1")) != 0 {
		t.Fatal("clear failed")
	}
}

func TestGesturesAndEscapes(t *testing.T) {
	f := start(t, p.ShareConfig{Mode: p.ShareInteractive}, 0)
	v := watch(t, f.LANURL)
	request(t, f.LANURL, "control", v.id, take, 204)
	for _, body := range []string{
		`{"kind":"pointer_up","x":10,"y":20}`,
		`{"kind":"pointer_down","x":50,"y":30}`,
		`{"kind":"pointer_move","x":60,"y":25}`,
		`{"kind":"pointer_up","x":90,"y":20}`,
		`{"kind":"wheel","x":120,"y":100,"delta_y":30}`,
		`{"kind":"key","key":"Back"}`, `{"kind":"key","key":"Enter"}`,
		`{"kind":"text","text":"a: # \"hi\"\n - expect: 中文"}`,
	} {
		request(t, f.LANURL, "input", v.id, body, 204)
	}
	v.Close()
	copy := f.RecordedSteps("s1")
	copy[0].Action.From.X = 88
	copy[1].Action.To = nil
	data, err := f.ExportReproYAML("s1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := client.ParseBatch(data)
	if err != nil || !reflect.DeepEqual(b.Steps, f.RecordedSteps("s1")) {
		t.Fatalf("%s %v", data, err)
	}
	a := b.Steps
	if len(a) != 6 || a[0].Action.From.X != 10 || a[1].Action.Kind != p.ActionSwipe || a[1].Action.From.X != 50 || a[1].Action.To.X != 90 || a[2].Action.To.Y != 70 || a[3].Action.Key != "Back" || a[4].Action.Key != "Enter" {
		t.Fatal(string(data))
	}
	f.ClearRecordedSteps("s1")
	if _, err := f.ExportReproYAML("s1"); err == nil {
		t.Fatal("empty batch")
	}
}

func TestStaticFrame(t *testing.T) {
	f := start(t, p.ShareConfig{}, 0)
	v := watch(t, f.LANURL)
	defer v.Close()
	eventually(t, time.Second, func() bool { return f.dev.calls.Load() >= 5 })
	watch(t, f.LANURL).Close()
	f.dev.frame.Store(&p.FramePacket{Format: "svg", Data: []byte("<svg>new</svg>")})
	var next p.FramePacket
	v.event(t, "frame", &next)
	if string(next.Data) != "<svg>new</svg>" {
		t.Fatal("duplicate frame", next.FrameID)
	}
}

func pngPacket(t *testing.T, width int) *p.FramePacket {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, 128))); err != nil {
		t.Fatal(err)
	}
	return &p.FramePacket{Width: width, Height: 128, Format: "png", Data: buf.Bytes()}
}

func TestStreamFormats(t *testing.T) {
	for _, tc := range []struct {
		width         int
		query, format string
	}{
		{128, "", "png"}, {128, "&format=jpeg", "jpeg"}, {1200, "", "jpeg"}, {1200, "&format=png", "png"},
	} {
		f := start(t, p.ShareConfig{}, 0)
		f.dev.frame.Store(pngPacket(t, tc.width))
		res := request(t, f.LANURL+tc.query, "stream", "", "", 200)
		v := stream{res.Body, bufio.NewScanner(res.Body), ""}
		var frame p.FramePacket
		v.event(t, "frame", &frame)
		v.Close()
		if frame.Width != tc.width || frame.Format != tc.format {
			t.Fatal("wrong format or guest dimensions")
		}
		if frame.Format == "jpeg" {
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame.Data))
			if err != nil || cfg.Width != min(900, tc.width) {
				t.Fatal(cfg, err)
			}
		}
	}
}

func TestVideoLifecycle(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	f := start(t, p.ShareConfig{MaxViewers: 1}, 0)
	f.dev.frame.Store(pngPacket(t, 256))
	request(t, f.LANURL+"bad", "video.mp4", "", "", 403)
	res := request(t, f.LANURL, "video.mp4", "", "", 200)
	request(t, f.LANURL, "stream", "", "", 429)
	reader := bufio.NewReader(res.Body)
	var data bytes.Buffer
	for !bytes.Contains(data.Bytes(), []byte("mdat")) && data.Len() < 65536 {
		b, err := reader.ReadByte()
		if err != nil {
			t.Fatal(err)
		}
		data.WriteByte(b)
	}
	if res.Header.Get("Content-Type") != "video/mp4" || !bytes.Contains(data.Bytes(), []byte("moof")) || !bytes.Contains(data.Bytes(), []byte("avc1")) {
		t.Fatal("missing fragmented H.264")
	}
	res.Body.Close()
	eventually(t, time.Second, func() bool { return f.ActiveEncodingCount() == 0 })
}

func TestReproFocusEpochAndPointer(t *testing.T) {
	f := start(t, p.ShareConfig{Mode: p.ShareInteractive}, 0)
	v := watch(t, f.LANURL)
	defer v.Close()
	request(t, f.LANURL, "control", v.id, take, 204)
	focus := func(epoch uint64, name string) {
		f.dev.ui.Store(&p.UISnapshot{Epoch: epoch, Nodes: []p.UINode{
			{Role: "textbox", Name: name, Focused: true, Interactive: true, Enabled: true, Bounds: p.Rect{W: 100, H: 100}},
		}})
	}
	input := func(body string) { request(t, f.LANURL, "input", v.id, body, 204) }
	focus(6, "old")
	input(tap)
	focus(7, "First")
	input(`{"kind":"pointer_down","x":12,"y":34}`)
	focus(7, "Changed")
	input(`{"kind":"pointer_up","x":12,"y":34}`)
	input(`{"kind":"text","text":"a"}`)
	focus(7, "Last")
	input(`{"kind":"text","text":"b"}`)
	steps := f.RecordedSteps("s1")
	if len(steps) != 4 || steps[0].Action.From == nil || steps[1].Action.Target.Name != "First" ||
		steps[1].Action.From != nil || steps[2].Action.Target.Name != "Changed" || steps[3].Action.Target.Name != "Last" {
		t.Fatal("stale UI, pointer pairing or text focus mismatch")
	}
}

func TestNoEncoder(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	f := start(t, p.ShareConfig{}, 0)
	request(t, f.LANURL, "video.mp4", "", "", 503)
	request(t, f.LANURL, "repro/clear", "", "{}", 403)
	request(t, f.LANURL, "repro.yaml", "", "", 403)
	if f.dev.calls.Load() != 0 {
		t.Fatal("unsupported endpoints started capture")
	}
}

// Viewers send screenshot pixels. The recorder finds the selector with the
// pixels per point of the frames, such as 3 on an iPhone simulator.
func TestReproUsesFrameScale(t *testing.T) {
	f := start(t, p.ShareConfig{Mode: p.ShareInteractive}, 0)
	f.dev.frame.Store(&p.FramePacket{Format: "svg", Data: []byte("<svg/>"), Scale: 3})
	btn := p.UINode{Role: "button", Name: "Submit", TestID: "btn_submit", Bounds: p.Rect{X: 100, Y: 200, W: 80, H: 44}, Enabled: true, Interactive: true}
	f.dev.ui.Store(&p.UISnapshot{Epoch: 7, Nodes: []p.UINode{btn}})
	v := watch(t, f.LANURL)
	defer v.Close()
	request(t, f.LANURL, "control", v.id, take, 204)
	// Pixel (420, 660) is point (140, 220), inside the button.
	request(t, f.LANURL, "input", v.id, `{"kind":"tap","x":420,"y":660}`, 204)
	steps := f.RecordedSteps("s1")
	if len(steps) != 1 || steps[0].Action.Target != (p.Selector{Role: "button", Name: "Submit", TestID: "btn_submit"}) || steps[0].Action.From != nil {
		t.Fatalf("%+v", steps)
	}
}

func TestPreviewJPEGScaling(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1000, 400))
	for y := range 400 {
		for x := range 1000 {
			src.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x ^ y), A: 0xff})
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, 900, 360))
	scaleNearest(dst, src, src.Bounds(), 900, 360)
	for y := range 360 {
		for x := range 900 {
			want := src.RGBAAt(x*1000/900, y*400/360)
			if got := dst.RGBAAt(x, y); got != want {
				t.Fatalf("pixel %d,%d = %v, want %v", x, y, got, want)
			}
		}
	}
	nrgba := image.NewNRGBA(image.Rect(10, 20, 1010, 420))
	for i := range nrgba.Pix {
		nrgba.Pix[i] = uint8(i * 31)
	}
	dst = image.NewRGBA(image.Rect(0, 0, 900, 360))
	b := nrgba.Bounds()
	scaleNearest(dst, nrgba, b, 900, 360)
	for _, p := range [][2]int{{0, 0}, {450, 180}, {899, 359}} {
		sx, sy := b.Min.X+p[0]*b.Dx()/900, b.Min.Y+p[1]*b.Dy()/360
		want := color.RGBAModel.Convert(nrgba.At(sx, sy)).(color.RGBA)
		if got := dst.RGBAAt(p[0], p[1]); got != want {
			t.Fatalf("NRGBA pixel %v = %v, want %v", p, got, want)
		}
	}
	for _, tc := range []struct {
		format string
		encode func(*bytes.Buffer) error
	}{
		{"png", func(buf *bytes.Buffer) error { return png.Encode(buf, src) }},
		{"jpeg", func(buf *bytes.Buffer) error { return jpeg.Encode(buf, src, &jpeg.Options{Quality: 80}) }},
	} {
		var buf bytes.Buffer
		if err := tc.encode(&buf); err != nil {
			t.Fatal(err)
		}
		out := previewJPEG(&p.FramePacket{Format: tc.format, Width: 1000, Height: 400, Data: buf.Bytes()})
		if out == nil {
			t.Fatalf("%s preview is nil", tc.format)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
		if err != nil || cfg.Width != 900 || cfg.Height != 360 {
			t.Fatalf("%s preview %dx%d: %v", tc.format, cfg.Width, cfg.Height, err)
		}
	}
}
