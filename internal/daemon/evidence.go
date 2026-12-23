package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/template"
	"clivm/internal/vision"
)

func (d *Daemon) evidenceRoutes(mux *http.ServeMux) {
	route(mux, d, "GET", p.SubScreenshot, func(s *session, ctx context.Context, _ struct{}, r *http.Request) (any, error) {
		som := r.URL.Query().Get("som")
		return s.screenshot(ctx, som == "1" || som == "true")
	})
	route(mux, d, "POST", p.SubRecordStart, func(s *session, ctx context.Context, q p.RecordStartRequest, _ *http.Request) (any, error) {
		if s.recorder != nil {
			return nil, invalid("already recording")
		}
		if q.FPS == 0 {
			q.FPS = 15
		}
		if q.FPS < 1 || q.FPS > 120 {
			return nil, invalid("fps must be 1..120")
		}
		// The sampler waits for whatever command comes next, and that may
		// last until the session ends.
		first, err := s.capture(providers.WithLatestFrame(ctx), s.info.Identity.Epoch)
		if err != nil {
			return nil, fmt.Errorf("record the screen: %w", err)
		}
		rec := &vision.SessionRecorder{Epoch: s.info.Identity.Epoch}
		if err := rec.Start(s.ctx, &startingWith{recordingDevice{s}, first}, q.FPS); err != nil {
			return nil, err
		}
		s.recorder = rec
		return p.RecordStartResponse{FPS: q.FPS}, nil
	})
	route(mux, d, "POST", p.SubRecordStop, func(s *session, ctx context.Context, q p.RecordStopRequest, _ *http.Request) (any, error) {
		if q.MP4Path == "" && q.StripPath == "" || filepath.Clean(q.MP4Path) == filepath.Clean(q.StripPath) {
			return nil, invalid("expected distinct recording output paths")
		}
		return s.stopRecording(ctx, q)
	})
	route(mux, d, "GET", p.SubShareRepro, func(s *session, _ context.Context, _ struct{}, _ *http.Request) (any, error) {
		return s.repro(false)
	})
	route(mux, d, "POST", p.SubShareReproClear, func(s *session, _ context.Context, _ struct{}, _ *http.Request) (any, error) {
		return s.repro(true)
	})
	route(mux, d, "POST", p.SubWarm, func(s *session, ctx context.Context, q p.WarmSnapshotRequest, _ *http.Request) (any, error) {
		return s.warm(ctx, q)
	})
}

func (s *session) capture(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if epoch != s.info.Identity.Epoch {
		return nil, errors.New("stale frame request")
	}
	// The hypervisor's framebuffer needs no guest helper and also shows the
	// pointer, UAC and the lock screen. Guest capture is the fallback.
	if display, ok := s.provider.(providers.DisplayCapturer); ok {
		data, w, h, err := display.CaptureFrame(ctx, s.info.Identity.InstanceID)
		if err == nil {
			return &p.FramePacket{Epoch: epoch, Format: "png", Width: w, Height: h, Scale: 1, Data: data, Captured: time.Now()}, nil
		}
		if !errors.Is(err, errors.ErrUnsupported) {
			return nil, err
		}
	}
	frame, err := s.device.CaptureFrame(ctx, epoch)
	if err != nil {
		return nil, err
	}
	if frame == nil || len(frame.Data) == 0 || frame.Epoch != 0 && frame.Epoch != epoch {
		return nil, errors.New("empty or stale frame")
	}
	return frame, nil
}

func (s *session) screenshot(ctx context.Context, som bool) (p.ScreenshotResponse, error) {
	var out p.ScreenshotResponse
	frame, err := s.capture(ctx, s.info.Identity.Epoch)
	if err != nil {
		return out, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(frame.Data))
	if err != nil {
		return out, err
	}
	out = p.ScreenshotResponse{Data: frame.Data, Format: "png", Width: cfg.Width, Height: cfg.Height, Annotated: som}
	if format != "png" {
		img, _, err := image.Decode(bytes.NewReader(frame.Data))
		if err != nil {
			return out, err
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return out, err
		}
		out.Data = buf.Bytes()
	}
	if som {
		ui, err := s.exec.InspectUI(ctx, p.UIQuery{Scope: "focused"})
		if err != nil {
			return out, err
		}
		nodes := ui.Nodes
		if modal := ui.SystemModal; modal != nil && modal.Status != p.OverlayNone {
			nodes = modal.Actions
		}
		data, marks, err := vision.AnnotateSetOfMarks(out.Data, nodes)
		if err != nil {
			return out, err
		}
		out.Data = data
		for _, m := range marks {
			out.Marks = append(out.Marks, p.ScreenshotMark(m))
		}
	}
	return out, nil
}

// startingWith gives a recording its first frame at once.
type startingWith struct {
	recordingDevice
	first *p.FramePacket
}

func (v *startingWith) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	if first := v.first; first != nil {
		v.first = nil
		return first, nil
	}
	return v.recordingDevice.CaptureFrame(ctx, epoch)
}

type recordingDevice struct{ s *session }

// Record from the hypervisor's display when the provider offers it, as QEMU
// does. That costs the guest nothing, leaves its helper free for input,
// shows the pointer and keeps working on the UAC secure desktop.
func (v recordingDevice) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	v.s.mu.Lock()
	defer v.s.mu.Unlock()
	return v.s.capture(providers.WithLatestFrame(ctx), epoch)
}

func (s *session) stopRecording(ctx context.Context, q p.RecordStopRequest) (p.RecordStopResponse, error) {
	rec := s.recorder
	if rec == nil {
		return p.RecordStopResponse{}, invalid("not recording")
	}
	s.recorder = nil
	// Keep ops across the join, but allow a queued sampler to take mu.
	s.mu.Unlock()
	defer s.mu.Lock()
	report, err := rec.Stop(ctx, q.MP4Path, q.StripPath)
	return p.RecordStopResponse(report), err
}

type reproProvider interface {
	ExportReproYAML(string) ([]byte, error)
	ClearRecordedSteps(string)
}

func (s *session) repro(clear bool) (p.ShareReproResponse, error) {
	var out p.ShareReproResponse
	manager, ok := s.share.(reproProvider)
	if !ok {
		return out, unsupported("share recorder unavailable")
	}
	id := s.info.Identity.SessionID
	// A browser input holds the share writer lock while calling back into
	// the session. Never take that lock while holding the session mutex.
	s.mu.Unlock()
	defer s.mu.Lock()
	if clear {
		manager.ClearRecordedSteps(id)
		return out, nil
	}
	data, err := manager.ExportReproYAML(id)
	if err != nil {
		return out, invalid(err.Error())
	}
	out.YAML = string(data)
	out.Steps = bytes.Count(data, []byte("\n  - action:"))
	return out, nil
}

func (s *session) warm(ctx context.Context, q p.WarmSnapshotRequest) (p.WarmSnapshotResponse, error) {
	out := p.WarmSnapshotResponse{Name: q.Name, Provider: s.info.Provider, TemplateDir: q.TemplateDir}
	if !filepath.IsLocal(q.Name) || filepath.Base(q.Name) != q.Name || q.Name == "." {
		return out, invalid("invalid snapshot name")
	}
	saver, ok := s.provider.(providers.WarmSnapshotSaver)
	if !ok {
		return out, unsupported("warm snapshots unavailable")
	}
	if q.TemplateDir != "" {
		m, err := template.ReadManifest(q.TemplateDir)
		if err != nil {
			return out, err
		}
		if m.Target != s.info.Target || m.Provider != s.info.Provider {
			return out, invalid("template does not match session")
		}
	}
	err := saver.SaveWarmSnapshot(ctx, s.info.Identity.InstanceID, q.Name)
	if errors.Is(err, errors.ErrUnsupported) {
		return out, unsupported("warm snapshots unavailable")
	}
	if err != nil {
		return out, err
	}
	out.CapturedAt = time.Now().UTC()
	if q.TemplateDir != "" {
		meta := template.WarmSnapshotMeta{Kind: template.WarmQEMU, RelativePath: q.Name, CapturedAt: out.CapturedAt}
		if s.info.Target == p.TargetAndroid {
			meta.Kind = template.WarmAndroid
			if _, err := os.Stat(filepath.Join(q.TemplateDir, "snapshots", q.Name)); err == nil {
				meta.RelativePath = "snapshots/" + q.Name
			}
		} else if s.info.Target == p.TargetMacOS {
			meta.Kind = template.WarmVZ
		}
		if _, err := template.RecordWarmSnapshot(q.TemplateDir, meta); err != nil {
			return out, fmt.Errorf("snapshot saved but template update failed: %w", err)
		}
	}
	return out, nil
}
