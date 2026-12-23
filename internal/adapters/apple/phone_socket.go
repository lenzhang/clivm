package apple

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// PhoneSocket is the control socket of a running virtual iPhone of vphone-cli
// (https://github.com/Lakr233/vphone-cli). Each connection takes one JSON line
// and answers with one, and connections do not wait for each other.
type PhoneSocket string

const (
	phoneTimeout  = time.Minute
	maxPhoneReply = 64 << 20
)

// PhoneError is an answer of the phone that says no.
type PhoneError struct{ Request, Code, Message string }

func (e *PhoneError) Error() string { return "virtual iPhone, " + e.Request + ": " + e.Message }

// Send asks for one thing and stores its result, if result is not nil.
func (s PhoneSocket) Send(ctx context.Context, msg map[string]any, result any) error {
	what := fmt.Sprint(cmp.Or(msg["method"], msg["t"]))
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	timeout := phoneTimeout
	switch what {
	case "push", "apps.install", "snapshot.save":
		timeout *= 10 // a big app, or all memory, on a busy Mac
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", string(s))
	if err != nil {
		return fmt.Errorf("virtual iPhone, %s: %w", what, err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	var data []byte
	if _, err = conn.Write(append(line, '\n')); err == nil {
		data, err = bufio.NewReaderSize(io.LimitReader(conn, maxPhoneReply), 64<<10).ReadBytes('\n')
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("virtual iPhone, %s: %w", what, cmp.Or(ctx.Err(), err, errors.New("no answer")))
	}
	var reply struct {
		OK         bool
		Error      string
		GuestError struct{ Code, Message string } `json:"guest_error"`
		Result     json.RawMessage
	}
	if err = json.Unmarshal(data, &reply); err != nil {
		return fmt.Errorf("virtual iPhone, %s: unexpected answer %.120q", what, data)
	}
	if !reply.OK {
		return &PhoneError{Request: what, Code: reply.GuestError.Code, Message: cmp.Or(reply.GuestError.Message, reply.Error, "failed")}
	}
	if result == nil {
		return nil
	}
	if err = json.Unmarshal(reply.Result, result); err != nil {
		return fmt.Errorf("virtual iPhone, %s: %w", what, err)
	}
	return nil
}

// Call runs a method of the guest's daemon.
func (s PhoneSocket) Call(ctx context.Context, method string, params map[string]any, result any) error {
	if params == nil {
		params = map[string]any{}
	}
	return s.Send(ctx, map[string]any{"t": "rpc", "method": method, "params": params}, result)
}
