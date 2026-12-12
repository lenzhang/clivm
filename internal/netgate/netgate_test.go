package netgate

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func gate(t *testing.T, origin string) *Gate {
	t.Helper()
	g, err := NewGate(origin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g
}

func proxyClient(t *testing.T, g *Gate, server *httptest.Server) *http.Client {
	t.Helper()
	u, err := url.Parse(g.URL())
	if err != nil {
		t.Fatal(err)
	}
	tr := server.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(u)
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

func request(t *testing.T, client *http.Client, method, target, body string, status int) (string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status {
		t.Fatalf("%s %s: got %d, want %d (%q %v)", method, target, res.StatusCode, status, b, err)
	}
	return string(b), res.Header
}

func TestMockRecovery(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, r.URL.RequestURI())
	}))
	defer srv.Close()
	g := gate(t, srv.URL)
	client := proxyClient(t, g, srv)
	addr, _ := url.Parse(srv.URL)
	headers := map[string]string{"X-Result": "retry"}
	id, err := g.AddMock(MockRule{Method: "get", HostPattern: addr.Hostname(), PathExact: "/items", Status: 500, Headers: headers, Body: "fault", RemainingHits: 1})
	if err != nil {
		t.Fatal(err)
	}
	headers["X-Result"] = "changed"
	g.ListMocks()[0].Headers["X-Result"] = "changed"
	body, h := request(t, client, "GET", srv.URL+"/items?q=one", "", 500)
	if h.Get("X-Result") != "retry" || body != "fault" || len(g.ListMocks()) != 0 {
		t.Fatal(h, body)
	}
	body, _ = request(t, client, "GET", srv.URL+"/items?q=two", "", 200)
	if body != "/items?q=two" || hits.Load() != 1 {
		t.Fatal(body, hits.Load())
	}
	tr := g.Traces(0)
	if len(tr) != 2 || tr[0].Seq != 1 || !tr[0].Mocked || tr[0].Status != 500 || tr[0].RuleID != id || tr[1].Mocked || len(g.Traces(1)) != 1 || len(g.Traces(2)) != 0 {
		t.Fatal(tr)
	}
	if _, err = g.AddMock(MockRule{PathPrefix: "/items", Status: 429}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		request(t, srv.Client(), "GET", g.URL()+"/items/2", "", 429)
	}
	g.ClearMocks()
	request(t, srv.Client(), "GET", g.URL()+"/items/2", "", 200)
}

func TestThrottleAndOffline(t *testing.T) {
	g := gate(t, "")
	body := strings.Repeat("a", 4*1024)
	if _, err := g.AddMock(MockRule{Body: body, DelayMS: 20}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetProfile(ThrottleProfile{LatencyMS: 70, BandwidthKBps: 20}); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 4 * time.Second}
	start := time.Now()
	res, err := client.Get(g.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if time.Since(start) < 85*time.Millisecond {
		t.Fatal("latency skipped")
	}
	data, err := io.ReadAll(res.Body)
	if err != nil || string(data) != body || time.Since(start) < 280*time.Millisecond {
		t.Fatalf("pacing: %v %v", time.Since(start), err)
	}
	if err = g.SetProfile(ThrottleProfile{Name: "offline"}); err != nil {
		t.Fatal(err)
	}
	request(t, client, "GET", g.URL(), "", 502)
	if err = g.SetProfile(ThrottleProfile{ErrorRate: 1.1}); err == nil {
		t.Fatal("accepted invalid profile")
	}
	if err = g.SetProfile(ThrottleProfile{ErrorRate: 0.5}); err != nil {
		t.Fatal(err)
	}
	sample := func() string {
		g.SetSeed(123)
		var sequence strings.Builder
		u, _ := url.Parse(g.URL())
		for range 20 {
			fmt.Fprint(&sequence, g.begin("GET", u).fail)
		}
		return sequence.String()
	}
	if a, b := sample(), sample(); a != b || !strings.Contains(a, "true") || !strings.Contains(a, "false") {
		t.Fatal(a, b)
	}
}

func TestCassette(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) != "order" {
			t.Error("request body lost")
		}
		w.Header().Add("X-Item", "one")
		w.Header().Add("X-Item", "two")
		w.Header().Set("Set-Cookie", "test=omitted")
		w.WriteHeader(201)
		fmt.Fprintf(w, "item-%d", hits.Add(1))
	}))
	defer srv.Close()
	g := gate(t, srv.URL)
	fixture := filepath.Join(t.TempDir(), "fixture.json")
	if err := g.StartRecord(); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	endpoint := g.URL() + "/cart?a=2"
	for range 2 {
		request(t, client, "POST", endpoint, "order", 201)
	}
	if err := g.StopRecord(fixture); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var entries []Interaction
	if err = json.Unmarshal(data, &entries); err != nil || len(entries) != 2 || len(entries[0].ReqBodyHash) != 64 || entries[0].URL != srv.URL+"/cart?a=2" || entries[0].RespHeaders.Get("Set-Cookie") != "" || strings.Contains(string(data), "order") {
		t.Fatalf("fixture %v %s", err, data)
	}
	if err = g.StartReplay(fixture); err != nil {
		t.Fatal(err)
	}
	request(t, client, "GET", endpoint, "", 502)
	if hits.Load() != 2 {
		t.Fatal("replay leaked to upstream")
	}
	srv.Close()
	if err = g.SetProfile(ThrottleProfile{Name: "offline"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"item-1", "item-2", "item-2"} {
		got, h := request(t, client, "POST", endpoint, "order", 201)
		if got != want || len(h.Values("X-Item")) != 2 {
			t.Fatal(got, h)
		}
	}
	request(t, client, "POST", endpoint, "other", 502)
	if traces := g.Traces(6); len(traces) != 1 || !strings.Contains(traces[0].Error, "unrecorded") {
		t.Fatal(traces)
	}
	concurrent(t, 24, func() int {
		res, err := client.Post(endpoint, "text/plain", strings.NewReader("order"))
		if err != nil {
			return 0
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if string(b) != "item-2" {
			return 0
		}
		return res.StatusCode
	}, map[int]int{201: 24})
	g.StopReplay()
	request(t, client, "POST", endpoint, "order", 502)
}

func concurrent(t *testing.T, n int, do func() int, want map[int]int) {
	t.Helper()
	var wg sync.WaitGroup
	statuses := make(chan int, n)
	for range n {
		wg.Add(1)
		go func() { defer wg.Done(); statuses <- do() }()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		want[s]--
	}
	for s, left := range want {
		if left != 0 {
			t.Errorf("unexpected count for %d, delta %d", s, left)
		}
	}
}

func TestConcurrentProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer server.Close()
	g := gate(t, "")
	client := proxyClient(t, g, server)
	if _, err := g.AddMock(MockRule{RemainingHits: 19, Status: 500}); err != nil {
		t.Fatal(err)
	}
	if err := g.StartRecord(); err != nil {
		t.Fatal(err)
	}
	concurrent(t, 64, func() int {
		g.Traces(0)
		g.ListMocks()
		res, err := client.Get(server.URL)
		if err != nil {
			return 0
		}
		defer res.Body.Close()
		io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}, map[int]int{500: 19, 204: 45})
	path := filepath.Join(t.TempDir(), "record.json")
	if err := g.StopRecord(path); err != nil {
		t.Fatal(err)
	}
	if traces := g.Traces(0); len(traces) != 64 {
		t.Fatal(len(traces))
	}
	for range len(g.traces) {
		g.finish(TraceEntry{Timestamp: time.Now()}, nil, nil)
	}
	if tr := g.Traces(0); len(tr) != len(g.traces) || tr[0].Seq != 65 || tr[len(tr)-1].Seq != 64+uint64(len(tr)) {
		t.Fatal("ring sequence")
	}
}

func TestHTTPS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "secure") }))
	defer srv.Close()
	g := gate(t, srv.URL)
	client := proxyClient(t, g, srv)
	if got, _ := request(t, client, "GET", srv.URL+"/test", "", 200); got != "secure" {
		t.Fatal(got)
	}
	client.CloseIdleConnections()
	if err := g.SetProfile(ThrottleProfile{Name: "offline"}); err != nil {
		t.Fatal(err)
	}
	if resp, err := client.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("offline CONNECT succeeded")
	}
	if err := g.SetProfile(ThrottleProfile{Name: "normal"}); err != nil {
		t.Fatal(err)
	}
	// Trust only the local test server's certificate for the reverse route.
	g.transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	fixture := filepath.Join(t.TempDir(), "https.json")
	if err := g.StartRecord(); err != nil {
		t.Fatal(err)
	}
	request(t, srv.Client(), "GET", g.URL()+"/test", "", 200)
	if err := g.StopRecord(fixture); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if err := g.StartReplay(fixture); err != nil {
		t.Fatal(err)
	}
	if got, _ := request(t, srv.Client(), "GET", g.URL()+"/test", "", 200); got != "secure" {
		t.Fatal(got)
	}
}
