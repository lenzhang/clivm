package share

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

func (s *session) connect(ctx context.Context, base, key string) error {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("expected http(s) relay base URL")
	}
	u.Path += tunnelPath + s.lease.ShareID
	c, err := s.dial(ctx, u, key)
	if err != nil {
		return err
	}

	// After the first successful registration, keep the same share link
	// across temporary network loss. Each reconnect requires fresh streams.
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				c.Close()
				return
			case <-c.done:
			}
			for delay := time.Second; ; delay = min(delay*2, 30*time.Second) {
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(delay):
				}
				next, err := s.dial(s.ctx, u, key)
				if err == nil {
					c = next
					break
				}
			}
		}
	}()
	return nil
}

func (s *session) dial(ctx context.Context, u *url.URL, key string) (*bufferedConn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	address := net.JoinHostPort(u.Hostname(), port)
	var conn net.Conn
	var err error
	if u.Scheme == "https" {
		conn, err = new(tls.Dialer).DialContext(ctx, "tcp", address)
	} else {
		conn, err = new(net.Dialer).DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return nil, err
	}
	c := &bufferedConn{Conn: conn, reader: bufio.NewReader(conn), done: make(chan struct{})}
	abort := context.AfterFunc(ctx, func() { c.Close() })
	defer func() {
		if abort() {
			c.Close()
		}
	}()
	req, err := http.NewRequest(http.MethodPost, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", upgrade)
	req.Header.Set("Clivm-Registration", key)
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	resp, err := http.ReadResponse(c.reader, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), upgrade) {
		return nil, fmt.Errorf("relay rejected upgrade (%d)", resp.StatusCode)
	}

	// Confirm that the reverse HTTP/2 channel works before advertising it.
	ready := make(chan struct{})
	var once sync.Once
	server := &http.Server{
		Protocols: h2(), ReadHeaderTimeout: 10 * time.Second,
		HTTP2: &http.HTTP2Config{SendPingTimeout: 20 * time.Second, PingTimeout: 10 * time.Second},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead && r.URL.Path == "/" {
				w.WriteHeader(http.StatusNoContent)
				once.Do(func() { close(ready) })
				return
			}
			s.ServeHTTP(w, r)
		}),
	}
	go server.Serve(&singleListener{conn: c})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("relay disconnected during registration")
	case <-ready:
		if !abort() {
			return nil, ctx.Err()
		}
		return c, nil
	}
}
