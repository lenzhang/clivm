package share

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// LANAuto has StartShare choose the address of this computer.
	LANAuto = "auto"
	// DefaultLANPort is preferred, so that one firewall rule is enough.
	DefaultLANPort = 7332
)

// lanServer serves the shares opened to the local network at one address of
// this computer. It exists only while there are such shares.
type lanServer struct {
	addr   netip.AddrPort
	http   *http.Server
	shares int
}

// address is an IPv4 address of this computer and the kind of its interface.
type address struct {
	ip     netip.Addr
	name   string
	direct bool // a point-to-point interface, such as a VPN tunnel
}

func addresses() ([]address, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []address
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue // it may have gone
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap().Is4() {
					out = append(out, address{ip.Unmap(), i.Name, i.Flags&net.FlagPointToPoint != 0})
				}
			}
		}
	}
	return out, nil
}

// LANAddress returns the address at which other devices of the local network
// reach this computer.
func LANAddress() (netip.Addr, error) {
	all, err := addresses()
	if err != nil {
		return netip.Addr{}, err
	}
	// Nothing is sent. The system only looks up its route.
	var route netip.Addr
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		route = c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		c.Close()
	}
	return chooseAddress(all, route)
}

// chooseAddress prefers the interface with the default route. A VPN often has
// that, and then the first network interface counts. Bridges lead to the
// virtual machines and containers of this computer.
func chooseAddress(all []address, route netip.Addr) (netip.Addr, error) {
	var first netip.Addr
	for _, a := range all {
		if a.direct || !a.ip.IsPrivate() || virtual(a.name) {
			continue
		}
		if a.ip == route {
			return a.ip, nil
		}
		if !first.IsValid() {
			first = a.ip
		}
	}
	if !first.IsValid() {
		return first, errors.New("this computer has no address in a local network: connect it, name one of its addresses, or use a relay")
	}
	return first, nil
}

func virtual(name string) bool {
	for _, prefix := range []string{"bridge", "br-", "docker", "podman", "veth", "virbr", "vmnet", "vmenet", "vEthernet"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// tailnet is the shared range of RFC 6598, which mesh VPNs give their devices.
var tailnet = netip.MustParsePrefix("100.64.0.0/10")

// checkAddress accepts a named address of this computer. The link is not
// encrypted, so it must not be reachable from the internet.
func checkAddress(name string, all []address) (netip.Addr, error) {
	ip, err := netip.ParseAddr(name)
	if err != nil {
		return ip, fmt.Errorf("invalid LAN address %q: name an IPv4 address of this computer", name)
	}
	var own []string
	for _, a := range all {
		if !a.ip.IsPrivate() && !a.ip.IsLinkLocalUnicast() && !tailnet.Contains(a.ip) {
			continue
		}
		if a.ip == ip {
			return ip, nil
		}
		own = append(own, a.ip.String())
	}
	return ip, fmt.Errorf("%s is not a local network address of this computer (%s)", ip, strings.Join(own, ", "))
}

// openLAN returns the origin for a share that the local network can reach, and
// the server to pass to closeLAN when that share ends. The server is nil if
// the daemon listens on such an address anyway.
func (m *Manager) openLAN(name string, port int) (string, *lanServer, error) {
	if port < 0 || port > 65535 {
		return "", nil, fmt.Errorf("invalid LAN port %d", port)
	}
	if name == LANAuto && port == 0 {
		if u, err := url.Parse(m.LANBaseURL); err == nil && u.Host != "" && !Loopback(m.LANBaseURL) {
			return m.LANBaseURL, nil, nil
		}
	}
	resolve := resolveLAN
	if m.resolveLAN != nil {
		resolve = m.resolveLAN
	}
	ip, err := resolve(name)
	if err != nil {
		return "", nil, err
	}
	return m.listenLAN(ip, port)
}

func resolveLAN(name string) (netip.Addr, error) {
	if name == LANAuto {
		return LANAddress()
	}
	all, err := addresses()
	if err != nil {
		return netip.Addr{}, err
	}
	return checkAddress(name, all)
}

func (m *Manager) listenLAN(ip netip.Addr, port int) (string, *lanServer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.lan {
		if s.addr.Addr() == ip && (port == 0 || int(s.addr.Port()) == port) {
			s.shares++
			return "http://" + s.addr.String(), s, nil
		}
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), strconv.Itoa(cmp.Or(port, DefaultLANPort))))
	if err != nil && port == 0 {
		ln, err = net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
	}
	if err != nil {
		return "", nil, fmt.Errorf("open the share to the local network: %w", err)
	}
	s := &lanServer{addr: ln.Addr().(*net.TCPAddr).AddrPort(), shares: 1}
	s.addr = netip.AddrPortFrom(s.addr.Addr().Unmap(), s.addr.Port())
	s.http = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.route(w, r, s) }),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	m.lan = append(m.lan, s)
	go s.http.Serve(ln)
	return "http://" + s.addr.String(), s, nil
}

// closeLAN closes the port with the last share that used it.
func (m *Manager) closeLAN(s *lanServer) {
	if s == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.shares--; s.shares > 0 {
		return
	}
	m.lan = slices.DeleteFunc(m.lan, func(other *lanServer) bool { return other == s })
	s.http.Close()
}

// Loopback tells whether only this computer can open the link.
func Loopback(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return u.Hostname() == "localhost" || err == nil && ip.IsLoopback()
}
