package share

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
)

func TestChooseAddress(t *testing.T) {
	ip := netip.MustParseAddr
	wifi, cable := address{ip("192.168.1.12"), "en1", false}, address{ip("192.168.1.166"), "en0", false}
	tunnel, vms := address{ip("10.8.0.2"), "utun3", true}, address{ip("192.168.64.1"), "bridge100", false}
	unset, public := address{ip("169.254.27.226"), "en8", false}, address{ip("203.0.113.7"), "en0", false}
	for _, c := range []struct {
		all   []address
		route string
		want  string
	}{
		{[]address{cable, wifi}, "192.168.1.12", "192.168.1.12"},
		{[]address{tunnel, vms, unset, cable, wifi}, "10.8.0.2", "192.168.1.166"},
		{[]address{vms, wifi}, "192.168.64.1", "192.168.1.12"},
		{[]address{tunnel, vms, unset, public}, "203.0.113.7", ""},
	} {
		got, err := chooseAddress(c.all, ip(c.route))
		if (err != nil) != (c.want == "") || err == nil && got.String() != c.want {
			t.Errorf("%v: %v %v", c, got, err)
		}
	}
	all := []address{cable, public, {ip("100.101.102.103"), "utun4", true}}
	for name, ok := range map[string]bool{"192.168.1.166": true, "100.101.102.103": true, "203.0.113.7": false, "192.168.1.1": false, "0.0.0.0": false, "en0": false, "127.0.0.1": false} {
		if got, err := checkAddress(name, all); (err == nil) != ok || ok && got.String() != name {
			t.Error(name, got, err)
		}
	}
}

func TestShareLAN(t *testing.T) {
	// The tests must not open a port to the network of whoever runs them.
	m := NewManager("http://127.0.0.1:1")
	m.resolveLAN = func(name string) (netip.Addr, error) {
		if name != LANAuto {
			return checkAddress(name, nil)
		}
		return netip.MustParseAddr("127.0.0.1"), nil
	}
	start := func(id string, cfg protocol.ShareConfig) (*protocol.ShareLease, error) {
		return m.StartShare(t.Context(), protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: id, Epoch: 1}, ExpiresAt: time.Now().Add(time.Hour)}, &device{}, cfg, nil)
	}
	must := func(id string, cfg protocol.ShareConfig) *protocol.ShareLease {
		t.Helper()
		lease, err := start(id, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.StopShare(t.Context(), id) })
		return lease
	}
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	status := func(link string) int {
		t.Helper()
		r, err := client.Get(link)
		if err != nil {
			return 0
		}
		r.Body.Close()
		return r.StatusCode
	}
	// Take the default port, or leave it to whoever has it.
	if busy, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(DefaultLANPort)); err == nil {
		defer busy.Close()
	}
	local := must("local", protocol.ShareConfig{})
	if !strings.HasPrefix(local.LANURL, "http://127.0.0.1:1/s/") || len(m.lan) != 0 {
		t.Fatal("a plain share opened a port", local.LANURL)
	}
	a := must("a", protocol.ShareConfig{LAN: LANAuto})
	b := must("b", protocol.ShareConfig{LAN: LANAuto})
	ua, _ := url.Parse(a.LANURL)
	ub, _ := url.Parse(b.LANURL)
	if ua.Host != ub.Host || ua.Port() == strconv.Itoa(DefaultLANPort) || len(m.lan) != 1 {
		t.Fatal(a.LANURL, b.LANURL)
	}
	if got := status(a.LANURL); got != 200 {
		t.Fatal(got)
	}
	hidden, _ := url.Parse(local.LANURL)
	hidden.Host = ua.Host
	if got := status(hidden.String()); got != 404 {
		t.Fatal("the port also serves a share that stayed on this computer", got)
	}
	if got := status("http://" + ua.Host + "/v1/sessions"); got != 404 {
		t.Fatal(got)
	}
	if err := m.StopShare(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := status(a.LANURL); got != 404 {
		t.Fatal(got)
	}
	if got := status(b.LANURL); got != 200 {
		t.Fatal(got)
	}
	if err := m.StopShare(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	if got := status(b.LANURL); got != 0 || len(m.lan) != 0 {
		t.Fatal("the port stayed open", got)
	}

	// The freed port can be asked for, and is then required.
	port, _ := strconv.Atoi(ua.Port())
	if c := must("c", protocol.ShareConfig{LAN: LANAuto, LANPort: port}); !strings.HasPrefix(c.LANURL, "http://"+ua.Host+"/") {
		t.Fatal(c.LANURL)
	}
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	for _, cfg := range []protocol.ShareConfig{
		{LAN: LANAuto, LANPort: taken.Addr().(*net.TCPAddr).Port}, {LAN: LANAuto, LANPort: 70000}, {LAN: "192.0.2.1"}, {LANPort: 7332},
	} {
		if _, err := start("d", cfg); err == nil {
			t.Errorf("%+v", cfg)
		}
	}
	if len(m.lan) != 1 || len(m.shares) != 2 {
		t.Fatal(m.lan, m.shares)
	}

	// A daemon that listens there anyway needs no other port.
	m = NewManager("http://192.0.2.10:7332/")
	if d := must("d", protocol.ShareConfig{LAN: LANAuto}); !strings.HasPrefix(d.LANURL, "http://192.0.2.10:7332/s/") || len(m.lan) != 0 {
		t.Fatal(d.LANURL)
	}
}

func TestLoopback(t *testing.T) {
	for link, want := range map[string]bool{"http://127.0.0.1:7331/s/x": true, "http://localhost:1/": true, "http://[::1]:1/": true, "http://192.168.1.2:7332/s/x": false, "https://relay.example.org/s/x": false} {
		if Loopback(link) != want {
			t.Error(link)
		}
	}
}
