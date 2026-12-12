package windows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"
)

// DialFunc allows a host vsock transport in place of loopback hostfwd.
type DialFunc func(context.Context, string) (net.Conn, error)
type Client struct {
	Address string
	Dial    DialFunc
	id      atomic.Uint64
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("Windows helper %d: %s", e.Code, e.Message) }
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dial := c.Dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil || host != "127.0.0.1" {
				return nil, errors.New("expected QEMU loopback hostfwd")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		}
	}
	conn, err := dial(ctx, c.Address)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	id := c.id.Add(1)
	if err = json.NewEncoder(conn).Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": id}); err != nil {
		return err
	}
	var reply struct {
		JSONRPC string
		ID      uint64
		Result  json.RawMessage
		Error   *RPCError
	}
	if err = json.NewDecoder(io.LimitReader(conn, 32<<20)).Decode(&reply); err != nil {
		return err
	}
	if reply.ID != id || reply.JSONRPC != "2.0" {
		return errors.New("invalid JSON-RPC response")
	}
	if reply.Error != nil {
		return reply.Error
	}
	if len(reply.Result) == 0 {
		return errors.New("missing helper result")
	}
	if out != nil {
		return json.Unmarshal(reply.Result, out)
	}
	return nil
}

func inaccessible(err error) bool {
	var e *RPCError
	return errors.As(err, &e) && e.Code == -32001
}
