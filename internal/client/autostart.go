package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func mayStart(socket string) bool {
	if os.Getenv("CLIVM_NO_AUTOSTART") == "1" || socket == "" {
		return false
	}
	home, err := os.UserHomeDir()
	return os.Getenv("CLIVM_AUTOSTART") == "1" || err == nil && socket == filepath.Join(home, ".clivm", "clivmd.sock")
}

func missingSocket(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "unix", path)
}

func daemonBinary() (string, error) {
	if exe, err := os.Executable(); err == nil {
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(exe), "clivmd")); err == nil {
			return path, nil
		}
	}
	return exec.LookPath("clivmd")
}

// EnsureDaemon waits for a healthy local daemon. The probe has its own
// transport so a failed health check cannot recursively start another process.
func EnsureDaemon(parent context.Context, socket string) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	probe := Client{base: "http://unix", http: &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return dialSocket(ctx, socket) },
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if _, err := probe.Health(ctx); !missingSocket(err) || !mayStart(socket) {
		return err
	}
	dir := filepath.Dir(socket)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	logPath := filepath.Join(dir, "clivmd.log")
	// Serialize competing CLI processes until the child accepts connections.
	lock := socket + ".starting"
	started := false
	for {
		if !started {
			err := os.Mkdir(lock, 0700)
			if err == nil {
				defer os.Remove(lock)
				if _, err := probe.Health(ctx); !missingSocket(err) {
					return err
				}
				if err := startDaemon(socket, logPath); err != nil {
					return err
				}
				started = true
			} else if !os.IsExist(err) {
				return err
			} else if st, err := os.Lstat(lock); err == nil && st.IsDir() && time.Since(st.ModTime()) > 10*time.Second {
				// Recover an empty lock directory left by an interrupted CLI.
				_ = os.Remove(lock)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for clivmd (see %s): %w", logPath, ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
		if _, err := probe.Health(ctx); err == nil {
			return nil
		}
	}
}

func startDaemon(socket, logPath string) error {
	bin, err := daemonBinary()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(bin, "--socket", socket)
	cmd.Stdout, cmd.Stderr = log, log
	detach(cmd)
	if err = cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
