package main

import (
	"errors"
	"os"
	"path/filepath"

	p "clivm/internal/protocol"
)

// The local daemon may have started in a different working directory.
func daemonPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return filepath.Abs(path)
}

// Replace files atomically with private permissions, including on overwrite.
func saveEvidence(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".clivm-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (c *command) screenshot() (any, error) {
	som := c.flags.Bool("som", false, "annotate UI nodes with numbered marks")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	sid, args, err := c.operands(pos, 1)
	if err != nil {
		return nil, err
	}
	out, err := c.daemon.Screenshot(c.ctx, sid, *som)
	if err != nil {
		return nil, err
	}
	out.SavedPath = c.outFile(args[0])
	return out, saveEvidence(out.SavedPath, out.Data)
}

func (c *command) record() (any, error) {
	fps := c.flags.Int("fps", 15, "frames per second (1..120)")
	strip := c.flags.String("strip", "", "contact strip PNG output")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) == 0 {
		return nil, errors.New("expected record start or stop")
	}
	switch pos[0] {
	case "start":
		sid, _, err := c.operands(pos[1:], 0)
		if err != nil {
			return nil, err
		}
		if *fps < 1 || *fps > 120 || *strip != "" {
			return nil, errors.New("expected record start [--fps 1..120]")
		}
		return c.daemon.RecordStart(c.ctx, sid, p.RecordStartRequest{FPS: *fps})
	case "stop":
		sid, args, err := c.operands(pos[1:], 1)
		if err != nil {
			return nil, err
		}
		mp4, err := daemonPath(c.outFile(args[0]))
		if err != nil {
			return nil, err
		}
		png, err := daemonPath(c.outFile(*strip))
		if err != nil {
			return nil, err
		}
		return c.daemon.RecordStop(c.ctx, sid, p.RecordStopRequest{MP4Path: mp4, StripPath: png})
	}
	return nil, errors.New("expected record start or stop")
}

func (c *command) network() (any, error) {
	var mock p.NetMockRequest
	f := c.flags
	f.StringVar(&mock.PathPrefix, "path", "", "mock URL path prefix")
	f.StringVar(&mock.Method, "method", "", "HTTP method")
	f.IntVar(&mock.Status, "status", 200, "HTTP response status")
	f.StringVar(&mock.Body, "body", "", "mock JSON body")
	f.IntVar(&mock.DelayMS, "delay-ms", 0, "extra latency in milliseconds")
	f.IntVar(&mock.Hits, "hits", 0, "maximum matches (0 for unlimited)")
	since := f.Uint64("since", 0, "trace cursor")
	pos, err := c.parse()
	if err != nil {
		return nil, err
	}
	if len(pos) == 0 {
		return nil, errors.New("missing net subcommand")
	}
	verb, args := pos[0], pos[1:]
	count := 0
	switch verb {
	case "status", "clear", "traces":
	case "mock":
		if mock.PathPrefix == "" {
			return nil, errors.New("net mock requires --path PREFIX")
		}
	case "throttle", "replay":
		count = 1
	case "record":
		if len(args) == 0 || (args[0] != "start" && args[0] != "stop") || len(args) > 2 {
			return nil, errors.New("expected net record start|stop [FILE]")
		}
		count = len(args)
	default:
		return nil, errors.New("unknown net subcommand")
	}
	sid, args, err := c.operands(args, count)
	if err != nil {
		return nil, err
	}
	ctx, d := c.ctx, c.daemon
	switch verb {
	case "status":
		return d.NetStatus(ctx, sid)
	case "clear":
		return d.NetClear(ctx, sid)
	case "traces":
		return d.NetTraces(ctx, sid, *since)
	case "mock":
		return d.NetMock(ctx, sid, mock)
	case "throttle":
		return d.NetThrottle(ctx, sid, p.NetThrottleRequest{Profile: args[0]})
	case "record":
		q := p.NetCassetteRequest{Operation: args[0]}
		if len(args) > 1 {
			q.Path, err = daemonPath(c.outFile(args[1]))
			if err != nil {
				return nil, err
			}
		}
		return d.NetRecord(ctx, sid, q)
	default:
		path, err := daemonPath(args[0])
		if err != nil {
			return nil, err
		}
		return d.NetReplay(ctx, sid, p.NetCassetteRequest{Path: path})
	}
}
