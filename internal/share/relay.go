package share

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"
)

// An HTTP/1.1 upgrade hands the outbound socket to net/http with roles
// reversed. HTTP/2 inside the socket supplies stream IDs, flow control and
// cancellation. With an https relay the entire exchange stays inside TLS.
const upgrade = "clivm-h2"
const tunnelPath = "/tunnel/"

func h2() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

// bufferedConn preserves bytes already read alongside the upgrade headers.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
	done   chan struct{}
	once   sync.Once
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
func (c *bufferedConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// RelayServer stores only live routes. Its zero value is ready to serve.
type RelayServer struct {
	mu     sync.Mutex
	routes map[string]*tunnel
}

func NewRelayServer() *RelayServer { return &RelayServer{} }

type tunnel struct {
	ready     chan struct{}
	proxy     *httputil.ReverseProxy
	transport *http.Transport
}

func (relay *RelayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, tunnelPath) {
		relay.register(w, r)
		return
	}
	id, action := route(r)
	relay.mu.Lock()
	t := relay.routes[id]
	relay.mu.Unlock()
	if t == nil {
		http.NotFound(w, r)
		return
	}
	select {
	case <-r.Context().Done():
		return
	case <-t.ready:
	}
	if t.proxy == nil {
		http.Error(w, "share unavailable", http.StatusBadGateway)
		return
	}
	if action == "live" {
		t.live(w, r)
		return
	}
	t.proxy.ServeHTTP(w, r)
}

// live joins a viewer's WebSocket to a two-way HTTP/2 stream in the tunnel,
// because HTTP/2 has no Upgrade. It forwards bytes and reads none of them.
func (t *tunnel) live(w http.ResponseWriter, r *http.Request) {
	key, err := wsKey(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in, out := io.Pipe()
	defer in.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://guest"+r.URL.RequestURI(), in)
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	// The browser waits for this answer. Give up with it.
	stop := context.AfterFunc(r.Context(), cancel)
	res, err := t.transport.RoundTrip(req)
	stop()
	if err != nil {
		http.Error(w, "share unavailable", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		http.Error(w, "share unavailable", res.StatusCode)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "upgrade unavailable", http.StatusBadRequest)
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Time{})
	if wsReply(conn, key) != nil {
		return
	}
	go func() {
		// Either side ending the connection ends both.
		defer cancel()
		_, err := io.Copy(out, rw.Reader)
		out.CloseWithError(err)
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			conn.SetWriteDeadline(time.Now().Add(2 * writeTimeout))
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (relay *RelayServer) register(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, tunnelPath)
	key := r.Header.Get("Clivm-Registration")
	if len(key) != 43 || id != shareID(key) || r.ContentLength != 0 ||
		!strings.EqualFold(r.Header.Get("Upgrade"), upgrade) {
		http.Error(w, "invalid registration", http.StatusBadRequest)
		return
	}
	t := &tunnel{ready: make(chan struct{})}
	relay.mu.Lock()
	if relay.routes == nil {
		relay.routes = make(map[string]*tunnel)
	}
	if relay.routes[id] != nil {
		relay.mu.Unlock()
		http.Error(w, "already connected", http.StatusConflict)
		return
	}
	relay.routes[id] = t
	relay.mu.Unlock()
	defer func() {
		relay.mu.Lock()
		delete(relay.routes, id)
		relay.mu.Unlock()
		if t.proxy == nil {
			close(t.ready)
		}
	}()

	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "upgrade unavailable", http.StatusBadRequest)
		return
	}
	c := &bufferedConn{Conn: conn, reader: rw.Reader, done: make(chan struct{})}
	defer c.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + upgrade + "\r\n\r\n")
	if rw.Flush() != nil {
		return
	}

	var dial sync.Once
	tr := &http.Transport{
		Protocols:          h2(),
		DisableCompression: true,
		HTTP2:              &http.HTTP2Config{SendPingTimeout: 20 * time.Second, PingTimeout: 10 * time.Second},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var socket net.Conn
			dial.Do(func() { socket = c })
			if socket != nil {
				return socket, nil
			}
			// The transport pools the tunnel connection only after handing
			// it to the registration request. A viewer request in that gap
			// asks for a second one. Hold that dial: the transport gives the
			// waiting request the pooled connection as soon as it is added.
			select {
			case <-c.done:
			case <-ctx.Done():
			}
			return nil, errors.New("tunnel closed")
		},
	}
	defer tr.CloseIdleConnections()
	// Start the transport read loop even with no viewers, so an idle
	// developer disconnect immediately removes its route.
	req, _ := http.NewRequest(http.MethodHead, "http://guest/", nil)
	res, err := tr.RoundTrip(req)
	if err != nil {
		return
	}
	res.Body.Close()
	conn.SetDeadline(time.Time{})
	t.transport = tr
	t.proxy = &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", "guest", "guest"
			pr.Out.Header = make(http.Header)
			pr.Out.Header.Set(viewerHeader, pr.In.Header.Get(viewerHeader))
		},
		// Never log a viewer URL (it contains a bearer token).
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "share unavailable", http.StatusBadGateway)
		},
	}
	close(t.ready)
	<-c.done
}

// singleListener gives http.Server one already-connected socket. Serve
// returns after accepting it; the per-connection goroutine owns its lifetime.
type singleListener struct{ conn net.Conn }

func (l *singleListener) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, io.EOF
	}
	c := l.conn
	l.conn = nil
	return c, nil
}
func (l *singleListener) Addr() net.Addr { return nil }
func (l *singleListener) Close() error   { return nil }
