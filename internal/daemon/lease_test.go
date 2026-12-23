package daemon

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// TestMain keeps recordings that the tests cut off out of the user's folder.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "clivm-recordings-")
	if err != nil {
		panic(err)
	}
	os.Setenv("CLIVM_RECORDINGS_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// screenDev has a picture that can be recorded.
type screenDev struct{ *devStub }

func (screenDev) CaptureFrame(_ context.Context, epoch uint64) (*p.FramePacket, error) {
	var b bytes.Buffer
	err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 16, 16)))
	return &p.FramePacket{Epoch: epoch, Data: b.Bytes()}, err
}

func screenRig(t *testing.T) *Daemon {
	t.Helper()
	rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}
	reg := Registry{Share: &shareStub{}}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return screenDev{&devStub{}}, nil
	}, nil)
	d := New(reg)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func up(t *testing.T, d *Daemon, seconds int) (sid, path string) {
	t.Helper()
	info, err := d.Up(t.Context(), p.UpRequest{LeaseTTLSeconds: seconds})
	if err != nil {
		t.Fatal(err)
	}
	return info.Identity.SessionID, p.RouteSessionByID + info.Identity.SessionID
}

func TestExtend(t *testing.T) {
	d := screenRig(t)
	h := d.Handler()
	sid, path := up(t, d, 1)
	s := d.lookup(sid)
	time.Sleep(800 * time.Millisecond) // into the last quarter
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if _, err := time.Parse(time.RFC3339, w.Header().Get(p.HeaderSessionEnds)); err != nil {
		t.Errorf("no reminder that the session ends: %v", w.Header())
	}

	var info p.SessionInfo
	rpc(t, h, "POST", path+"/"+p.SubExtend, `{"ttl_seconds":3600}`, 200, &info)
	if left := time.Until(info.ExpiresAt); left < 59*time.Minute || left > time.Hour {
		t.Fatalf("%s left", left)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if got := w.Header().Get(p.HeaderSessionEnds); got != "" {
		t.Errorf("still reminds: %s", got)
	}
	// Less time than is left changes nothing, and none asks for as much again.
	first := info.ExpiresAt
	rpc(t, h, "POST", path+"/"+p.SubExtend, `{"ttl_seconds":60}`, 200, &info)
	if !info.ExpiresAt.Equal(first) {
		t.Errorf("shortened to %s", info.ExpiresAt)
	}
	rpc(t, h, "POST", path+"/"+p.SubExtend, "", 200, &info)
	if !info.ExpiresAt.After(first) || time.Until(info.ExpiresAt) > time.Hour {
		t.Errorf("extended to %s", info.ExpiresAt)
	}
	if listed := d.List()[0].ExpiresAt; !listed.Equal(info.ExpiresAt) {
		t.Errorf("listed %s, want %s", listed, info.ExpiresAt)
	}
	rpc(t, h, "POST", path+"/"+p.SubExtend, `{"ttl_seconds":-1}`, 400, nil)
	select {
	case <-s.done:
		t.Fatal("ended at the first end of its lease")
	case <-time.After(400 * time.Millisecond):
	}
	rpc(t, h, "POST", path+"/"+p.SubDown, "", 200, nil)
	var gone p.APIError
	rpc(t, h, "POST", path+"/"+p.SubExtend, "", 404, &gone)
	if gone.Code != missing.code || !strings.Contains(gone.Message, "ended at") || strings.Contains(gone.Message, "lease") {
		t.Error(gone)
	}
}

// A long deploy or batch must not keep the caller from saving its session.
func TestExtendDuringOperation(t *testing.T) {
	d, dev := rigBlocking(t)
	defer dev.unblock()
	_, path := up(t, d, 0)
	h := d.Handler()
	go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", path+"/"+p.SubUI, strings.NewReader("{}")))
	<-dev.entered
	done := make(chan p.SessionInfo, 1)
	go func() {
		var info p.SessionInfo
		rpc(t, h, "POST", path+"/"+p.SubExtend, `{"ttl_seconds":14400}`, 200, &info)
		done <- info
	}()
	select {
	case info := <-done:
		if time.Until(d.List()[0].ExpiresAt) < 3*time.Hour || time.Until(info.ExpiresAt) < 3*time.Hour {
			t.Error(info.ExpiresAt)
		}
	case <-time.After(5 * time.Second):
		t.Error("waits for the operation")
	}
}

func TestExpiredSessionExplains(t *testing.T) {
	d := screenRig(t)
	h := d.Handler()
	sid, path := up(t, d, 1)
	s := d.lookup(sid)
	rpc(t, h, "POST", path+"/"+p.SubRecordStart, `{"fps":10}`, 200, nil)
	var cut p.APIError
	rpc(t, h, "POST", path+"/"+p.SubDeploy, `{"artifact_path":"demo","wait_stable_ms":5000}`, 404, &cut)
	if !strings.Contains(cut.Message, "lease ran out during this command") {
		t.Error(cut)
	}
	<-s.done
	var gone p.APIError
	rpc(t, h, "GET", path, "", 404, &gone)
	if gone.Code != missing.code || !strings.Contains(gone.Message, "lease ran out") || !strings.Contains(gone.Message, os.Getenv("CLIVM_RECORDINGS_DIR")) {
		t.Error(gone)
	}
	rpc(t, h, "GET", p.RouteSessionByID+"never", "", 404, &gone)
	if gone.Message != missing.message {
		t.Error(gone)
	}
}

// A recording has its first picture when record start returns, so a screen that
// has none is known then and not after the test.
func TestRecordStartTakesPicture(t *testing.T) {
	d, _, dev := rig(t)
	h := d.Handler()
	_, path := up(t, d, 0)
	before := dev.frames.Load()
	rpc(t, h, "POST", path+"/"+p.SubRecordStart, `{"fps":1}`, 200, nil)
	if dev.frames.Load() == before {
		t.Error("no picture yet")
	}
	rpc(t, h, "POST", path+"/"+p.SubRecordStop, `{"mp4_path":"x.mp4"}`, 500, nil) // no real picture
	dev.empty = true
	var no p.APIError
	rpc(t, h, "POST", path+"/"+p.SubRecordStart, `{}`, 500, &no)
	if !strings.Contains(no.Message, "record the screen: empty") {
		t.Error(no)
	}
	rpc(t, h, "POST", path+"/"+p.SubRecordStop, `{"mp4_path":"x.mp4"}`, 400, nil)
}

// Whoever forgets record stop keeps the video.
func TestUnfinishedRecordingIsKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "recordings")
	t.Setenv("CLIVM_RECORDINGS_DIR", dir)
	d := screenRig(t)
	h := d.Handler()
	_, path := up(t, d, 0)
	check := func(saved string) {
		t.Helper()
		info, err := os.Stat(saved)
		if err != nil || info.Size() == 0 || filepath.Dir(saved) != dir {
			t.Fatalf("saved as %q: %v", saved, err)
		}
	}
	record := func() {
		t.Helper()
		rpc(t, h, "POST", path+"/"+p.SubRecordStart, `{"fps":10}`, 200, nil)
		time.Sleep(200 * time.Millisecond)
	}
	record()
	var info p.SessionInfo
	rpc(t, h, "POST", path+"/"+p.SubReset, `{"scope":"process"}`, 200, &info)
	check(info.SavedRecording)
	if err := os.Remove(info.SavedRecording); err != nil {
		t.Fatal(err)
	}
	record()
	var end p.DownResponse
	rpc(t, h, "POST", path+"/"+p.SubDown, "", 200, &end)
	if !end.OK {
		t.Error(end)
	}
	check(end.SavedRecording)
}

func TestEndedSessionsAreForgotten(t *testing.T) {
	d := New(Registry{})
	for i := range maxEnded + 5 {
		d.rememberLocked(endedSession{id: string(rune('a' + i))})
	}
	if len(d.ended) != maxEnded || d.gone("a", "") != error(missing) {
		t.Fatal(len(d.ended))
	}
}
