package hybrid

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"clivm/internal/protocol"
)

// Independent server-side parser verifies the client's mask and length.
func clientFrame(r io.Reader, op byte) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	if h[0] != 128|op || h[1]&128 == 0 {
		return nil, fmt.Errorf("bad frame header %v", h)
	}
	size := uint64(h[1] & 127)
	switch size {
	case 126:
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		size = uint64(n)
	case 127:
		if err := binary.Read(r, binary.BigEndian, &size); err != nil {
			return nil, err
		}
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	for i := range data {
		data[i] ^= mask[i%4]
	}
	return data, nil
}

func TestWebView(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"id":"one","type":"page","webSocketDebuggerUrl":"ws://%s/devtools/page/one"}]`, r.Host)
	})
	done := make(chan struct{})
	mux.HandleFunc("/devtools/page/one", func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		key := r.Header.Get("Sec-WebSocket-Key")
		if r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Upgrade") != "websocket" || key == "" {
			t.Error("upgrade headers")
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		digest := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(digest[:]))
		rw.Flush()
		body, err := clientFrame(rw, 1)
		var req struct {
			ID     int
			Method string
			Params struct {
				Expression    string
				ReturnByValue bool
			}
		}
		if err != nil || json.Unmarshal(body, &req) != nil || req.ID != 1 || req.Method != "Runtime.evaluate" || !req.Params.ReturnByValue || !strings.Contains(req.Params.Expression, "getBoundingClientRect()") {
			t.Errorf("bad request: %s %v", body, err)
			return
		}
		payload := `{"id":1,"result":{"result":{"value":{"dpr":2,"elements":[
   {"tagName":"BUTTON","testID":"go","name":"Go","x":10.5,"y":15,"width":50,"height":20,"focused":true},
   {"tagName":"input","id":"q","value":"search","disabled":true,"x":2,"y":35,"width":25,"height":10},
   {"tagName":"h2","name":"Title","width":10,"height":5},
   {"tagName":"a","width":0,"height":10}
  ]}}}}`
		rw.Write([]byte{0x81, 2, '{', '}', 1, 2})
		rw.WriteString(payload[:2])
		rw.Write([]byte{0x89, 1, 'p', 0x80, 126})
		binary.Write(rw, binary.BigEndian, uint16(len(payload)-2))
		rw.WriteString(payload[2:])
		rw.Flush()
		if pong, err := clientFrame(rw, 10); err != nil || string(pong) != "p" {
			t.Errorf("pong: %q %v", pong, err)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	targets, err := DiscoverTargets(t.Context(), port)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets: %v %v", targets, err)
	}
	host := protocol.UINode{Role: "WebView", Ref: "@e2", WindowID: "main", Bounds: protocol.Rect{X: 0, Y: 120, W: 400, H: 600}}
	src, err := InspectWebView(t.Context(), targets[0], host, 0)
	if err != nil || len(src.Nodes) != 3 {
		t.Fatalf("inspect: %+v %v", src, err)
	}
	<-done
	b, q, h := src.Nodes[0], src.Nodes[1], src.Nodes[2]
	if b.Bounds != (protocol.Rect{X: 21, Y: 150, W: 100, H: 40}) || b.WindowID != "main" || b.ParentItem != "@e2" || !b.Interactive || !b.Enabled || !b.Focused || b.TestID != "go" {
		t.Fatal(b)
	}
	if q.Role != "textbox" || q.Enabled || q.TestID != "q" || q.Value != "search" || h.Role != "heading" || h.Interactive {
		t.Fatal(q, h)
	}
	snap := &protocol.UISnapshot{Revision: 42, Truncated: true, TotalNodes: 20, Nodes: []protocol.UINode{{Ref: "@e4", Children: []protocol.UINode{host}}}, SystemModal: &protocol.SystemModal{Actions: []protocol.UINode{{Ref: "@e7"}}}}
	out, err := GraftHybridNodes(snap, src)
	if err != nil {
		t.Fatal(err)
	}
	child := out.Nodes[0].Children[0].Children[0]
	if child.Ref != "@e8" || child.Bounds != b.Bounds || child.SubtreeRevision != 42 || out.TotalNodes != 23 || out.ReturnedNodes != 5 || snap.Nodes[0].Children[0].Children != nil || src.Nodes[0].Ref != "" {
		t.Fatalf("%+v", out)
	}
}

func TestFlutter(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/clivm/flutter/semantics", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"transform":[2,0,0,0,0,2,0,0,0,0,1,0,3,4,0,1],"children":[
   {"label":"Save","identifier":"save","flags":{"isButton":true,"isEnabled":false},
    "offset":{"x":2,"y":3},"rect":{"left":1,"top":2,"right":21,"bottom":12},
    "children":[{"rect":{"width":8,"height":9},"flags":{"isChecked":true}}]},
   {"rect":{"w":8,"h":8},"flags":{"isTextField":true,"isFocused":true},"value":"abc"},
   {"rect":{"w":8,"h":8},"flags":{"isToggled":false}},
   {"rect":{"w":8,"h":8},"flags":{"isHidden":true}}
  ]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	src, err := InspectFlutter(t.Context(), srv.URL, protocol.UINode{}, 2)
	if err != nil || len(src.Nodes) != 3 {
		t.Fatalf("%+v %v", src, err)
	}
	a, b, c := src.Nodes[0], src.Nodes[1], src.Nodes[2]
	if a.Bounds != (protocol.Rect{X: 18, Y: 28, W: 80, H: 40}) || a.Enabled || a.Role != "button" || a.TestID != "save" || a.Children[0].Value != "true" || !b.Enabled || !b.Focused || b.Value != "abc" || c.Role != "switch" || c.Value != "false" {
		t.Fatal(src)
	}
	snap := &protocol.UISnapshot{FocusedWindow: "main", Nodes: []protocol.UINode{{Ref: "@e5", Role: "FlutterView", Bounds: protocol.Rect{Y: 120}}}}
	merged, err := GraftHybridNodes(snap, src, HybridSource{Kind: WebView, Nodes: []protocol.UINode{{Ref: "@e5"}}})
	if err != nil {
		t.Fatal(err)
	}
	n := merged.Nodes[0].Children[0]
	if n.Bounds.Y != 148 || n.ParentItem != "@e5" || n.Children[0].ParentItem != n.Ref || n.WindowID != "main" || merged.Nodes[1].Ref != "@e10" || merged.TotalNodes != 6 || merged.ReturnedNodes != 6 {
		t.Fatal(merged)
	}
}

func TestFramingAndLoopback(t *testing.T) {
	var buf bytes.Buffer
	p := bytes.Repeat([]byte("a"), 70000)
	if err := writeFrame(bufio.NewWriter(&buf), 1, p); err != nil {
		t.Fatal(err)
	}
	if data, err := clientFrame(&buf, 1); err != nil || !bytes.Equal(data, p) {
		t.Fatal("large frame", err)
	}
	for _, bad := range [][]byte{{0x81, 0x80}, {0x80, 0}, {0x89, 126}, {0x81, 127, 255, 255, 255, 255, 255, 255, 255, 255}} {
		rw := bufio.NewReadWriter(bufio.NewReader(bytes.NewReader(bad)), bufio.NewWriter(io.Discard))
		if _, err := readMessage(rw); err == nil {
			t.Fatal("accepted malformed frame")
		}
	}
	if _, err := InspectWebView(t.Context(), Target{WebSocketDebuggerURL: "ws://example.invalid:8080/"}, protocol.UINode{}, 0); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatal(err)
	}
	if _, err := InspectFlutter(t.Context(), "http://example.invalid:8080", protocol.UINode{}, 1); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatal(err)
	}
}
