package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"clivm/internal/netgate"
	p "clivm/internal/protocol"
)

type sessionNetwork struct {
	gate   *netgate.Gate
	status p.NetStatusResponse
}

func (n *sessionNetwork) start() error {
	if n.gate != nil {
		return nil
	}
	g, err := netgate.NewGate(os.Getenv("CLIVM_NET_UPSTREAM"))
	if err != nil {
		return fmt.Errorf("CLIVM_NET_UPSTREAM of clivmd: %w", err)
	}
	n.gate = g
	n.status = p.NetStatusResponse{NetProxyURL: g.URL(), NetGatewayURL: g.URL(), Profile: "normal"}
	return nil
}

func netRoute[T any](mux *http.ServeMux, d *Daemon, method, path string, apply func(context.Context, *sessionNetwork, T) error) {
	route(mux, d, method, path, func(s *session, ctx context.Context, q T, _ *http.Request) (any, error) {
		n := &s.network
		if err := n.start(); err != nil {
			return nil, err
		}
		n.status.RuleID = ""
		if err := apply(ctx, n, q); err != nil {
			return nil, err
		}
		n.status.Mocks = len(n.gate.ListMocks())
		return n.status, nil
	})
}

func (d *Daemon) networkRoutes(mux *http.ServeMux) {
	netRoute(mux, d, "GET", p.SubNetStatus, func(context.Context, *sessionNetwork, struct{}) error { return nil })
	netRoute(mux, d, "POST", p.SubNetMock, func(_ context.Context, n *sessionNetwork, q p.NetMockRequest) error {
		if !strings.HasPrefix(q.PathPrefix, "/") {
			return invalid("expected a path prefix starting with /")
		}
		id, err := n.gate.AddMock(netgate.MockRule{Method: q.Method, PathPrefix: q.PathPrefix, Status: q.Status, Body: q.Body, DelayMS: q.DelayMS, RemainingHits: q.Hits, Headers: map[string]string{"Content-Type": "application/json"}})
		if err != nil {
			return invalid(err.Error())
		}
		n.status.RuleID = id
		return nil
	})
	netRoute(mux, d, "POST", p.SubNetClear, func(_ context.Context, n *sessionNetwork, _ struct{}) error {
		n.gate.ClearMocks()
		n.gate.StopReplay()
		n.status.Replaying = false
		if !n.status.Recording {
			n.status.CassettePath = ""
		}
		return nil
	})
	netRoute(mux, d, "POST", p.SubNetThrottle, func(_ context.Context, n *sessionNetwork, q p.NetThrottleRequest) error {
		switch q.Profile {
		case "normal", "3g", "weak", "flaky", "offline":
		default:
			return invalid("unknown network profile")
		}
		if err := n.gate.SetProfile(netgate.ThrottleProfile{Name: q.Profile}); err != nil {
			return err
		}
		n.status.Profile = q.Profile
		return nil
	})
	netRoute(mux, d, "POST", p.SubNetRecord, func(ctx context.Context, n *sessionNetwork, q p.NetCassetteRequest) error {
		switch q.Operation {
		case "start":
			if err := n.gate.StartRecord(); err != nil {
				return invalid(err.Error())
			}
			n.status.Recording = true
			n.status.CassettePath = q.Path
		case "stop":
			if !n.status.Recording {
				return invalid("not recording a cassette")
			}
			if q.Path == "" {
				q.Path = n.status.CassettePath
			}
			if q.Path == "" {
				return invalid("cassette file required at start or stop")
			}
			n.status.Recording = false
			n.status.CassettePath = q.Path
			return n.gate.StopRecordContext(ctx, q.Path)
		default:
			return invalid("expected record start or stop")
		}
		return nil
	})
	netRoute(mux, d, "POST", p.SubNetReplay, func(_ context.Context, n *sessionNetwork, q p.NetCassetteRequest) error {
		if q.Path == "" {
			return invalid("cassette file required")
		}
		if err := n.gate.StartReplay(q.Path); err != nil {
			return err
		}
		n.status.Replaying = true
		n.status.CassettePath = q.Path
		return nil
	})
	route(mux, d, "GET", p.SubNetTraces, func(s *session, _ context.Context, _ struct{}, r *http.Request) (any, error) {
		var out p.NetTracesResponse
		if raw := r.URL.Query().Get("since"); raw != "" {
			since, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				return nil, invalid("invalid trace cursor")
			}
			out.Cursor = since
		}
		if err := s.network.start(); err != nil {
			return nil, err
		}
		for _, tr := range s.network.gate.Traces(out.Cursor) {
			out.Traces = append(out.Traces, p.NetTrace(tr))
			out.Cursor = tr.Seq
		}
		return out, nil
	})
}
