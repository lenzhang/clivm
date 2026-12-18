package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"clivm/internal/client"
	"clivm/internal/daemon"
	"clivm/internal/protocol"
	"clivm/internal/share"
	"clivm/internal/storage"
	"clivm/internal/version"
)

// Platform-specific files or tests can override registry before run().
var registry daemon.Registry

func main() {
	socket := os.Getenv(protocol.EnvSocketPath)
	tiers := storage.ResolveTierConfig()
	flag.StringVar(&tiers.EphemeralRoot, "work-dir", tiers.EphemeralRoot, "local directory for ephemeral instances")
	flag.StringVar(&socket, "socket", socket, "Unix socket path")
	listen := flag.String("listen", "", "optional loopback TCP control address, e.g. 127.0.0.1:7331")
	shareListen := flag.String("share-listen", "127.0.0.1:0", "TCP address for isolated /s/* share preview server (e.g. 0.0.0.0:7332 for LAN)")
	sharePublicURL := flag.String("share-url", "", "optional LAN base URL advertised by clivm share")
	showVersion := flag.Bool("version", false, "print the daemon version and exit")
	flag.Parse()
	info := version.Current()
	build := fmt.Sprintf("clivmd version %s (commit %s, %s/%s)", info.Version, info.Commit, info.GOOS, info.GOARCH)
	if *showVersion {
		fmt.Println(build)
		return
	}
	log.Print(build)
	if socket == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatal(err)
		}
		socket = filepath.Join(home, ".clivm", "clivmd.sock")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	shareLN, shareMgr, err := startShareListener(*shareListen, *sharePublicURL)
	if err != nil {
		log.Fatal(err)
	}
	if shareLN != nil {
		defer shareLN.Close()
	}

	reg := registry
	if reg.Share == nil {
		reg = buildTieredRegistry(shareMgr, unixnuConfigFromEnv(), tiers)
	}

	if err := runWithShare(ctx, socket, *listen, reg, shareLN, shareMgr); err != nil {
		log.Fatal(err)
	}
}

func startShareListener(shareListen, sharePublicURL string) (net.Listener, *share.Manager, error) {
	if shareListen == "" {
		return nil, share.NewManager(sharePublicURL), nil
	}
	ln, err := net.Listen("tcp", shareListen)
	if err != nil {
		return nil, nil, err
	}
	baseURL := sharePublicURL
	if baseURL == "" {
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = detectLANIP()
		}
		baseURL = fmt.Sprintf("http://%s:%s", host, port)
	}
	return ln, share.NewManager(baseURL), nil
}

func detectLANIP() string {
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func run(ctx context.Context, socket, listen string, reg daemon.Registry) error {
	return runWithShare(ctx, socket, listen, reg, nil, nil)
}

func runWithShare(ctx context.Context, socket, listen string, reg daemon.Registry, shareLN net.Listener, shareMgr *share.Manager) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		return err
	}
	// Never displace a live daemon or unlink unrelated files on autostart.
	if st, err := os.Lstat(socket); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("control path is not a socket: %s", socket)
		}
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err == nil {
			conn.Close()
			return fmt.Errorf("control socket already in use: %s", socket)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	unix, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer unix.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	workspace, _ := os.Getwd()
	record := client.DaemonRecord{PID: os.Getpid(), Socket: socket, WorkspaceDir: workspace, StartedAt: time.Now().UTC()}
	if err := client.RegisterDaemon(record); err != nil {
		log.Printf("cannot register daemon for ps --all: %v", err)
	} else {
		defer client.UnregisterDaemon(socket)
	}
	listeners := []net.Listener{unix}
	if listen != "" {
		addr, err := net.ResolveTCPAddr("tcp", listen)
		if err != nil {
			return err
		}
		if !addr.IP.IsLoopback() {
			return errors.New("daemon TCP control listener requires a loopback address")
		}
		tcp, err := net.ListenTCP("tcp", addr)
		if err != nil {
			return err
		}
		defer tcp.Close()
		listeners = append(listeners, tcp)
	}
	return serveWithShare(ctx, reg, listeners, shareLN, shareMgr)
}

func serve(ctx context.Context, reg daemon.Registry, listeners []net.Listener) error {
	return serveWithShare(ctx, reg, listeners, nil, nil)
}

func serveWithShare(ctx context.Context, reg daemon.Registry, listeners []net.Listener, shareLN net.Listener, shareMgr *share.Manager) error {
	var err error
	d := daemon.New(reg)
	controlServer := http.Server{Handler: d.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	var shareServer *http.Server
	extra := 0
	if shareLN != nil && shareMgr != nil {
		extra = 1
		// Share server ONLY mounts shareMgr.Handler() (/s/*), never /v1/* daemon control!
		shareServer = &http.Server{Handler: shareMgr.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
	}
	stopped := make(chan error, len(listeners)+extra)
	for _, l := range listeners {
		l := l
		log.Printf("clivmd control listening on %s", l.Addr())
		go func() { stopped <- controlServer.Serve(l) }()
	}
	if shareServer != nil {
		log.Printf("clivmd share preview listening on %s", shareLN.Addr())
		go func() { stopped <- shareServer.Serve(shareLN) }()
	}
	select {
	case <-ctx.Done():
	case err = <-stopped:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	if shareServer != nil {
		if sErr := shareServer.Shutdown(shutdown); sErr != nil {
			err = errors.Join(err, sErr, shareServer.Close())
		}
	}
	if shutdownErr := controlServer.Shutdown(shutdown); shutdownErr != nil {
		err = errors.Join(err, shutdownErr, controlServer.Close())
	}
	return errors.Join(err, <-closed)
}
