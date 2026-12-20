package android

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const guestJar = "/data/local/tmp/clivm-fastui.jar"

type fastUI struct {
	mu         sync.Mutex
	jar, port  string
	key        string
	control    bool
	client     *http.Client
	retryAfter time.Time
}

func (f *fastUI) request(ctx context.Context, method, path string) ([]byte, error) {
	timeout := 300 * time.Millisecond
	switch {
	case path == "/dump":
		// Allow 500 ms for the first window, plus traversal and transfer.
		timeout = time.Second
	case strings.HasPrefix(path, "/tap/"):
		// The server injects synchronously, so it answers once the app has
		// taken the touch. Shortly after boot that took 1.3 s on a real
		// emulator. Android waits 5 s for input before it reports an ANR.
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+f.port+path, nil)
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("X-Clivm-Key", f.key)
	}
	resp, err := f.client.Do(req)
	if method == http.MethodPost && path == "/release" {
		// Both HTTP and XML failures can trigger fallback. Give Android time
		// to unregister UiAutomation before uiautomator takes its place.
		defer time.Sleep(80 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("FastUI %s: %s", path, resp.Status)
	}
	if path == "/health" {
		f.control = resp.Header.Get("X-Clivm-Control") == "1"
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if len(data) > limit {
		return nil, errors.New("oversized FastUI response")
	}
	return data, err
}

func (f *fastUI) healthy(ctx context.Context) bool {
	data, err := f.request(ctx, http.MethodGet, "/health")
	var status struct{ OK bool }
	return err == nil && json.Unmarshal(data, &status) == nil && status.OK
}

// EnableFastUI attaches to a resident server (including one restored with the
// AVD) or starts it. The forward belongs to this adapter, never the whole host.
func (a *Adapter) EnableFastUI(ctx context.Context, jarPath string) error {
	if err := ValidateEmulatorSerial(a.Serial); err != nil {
		return err
	}
	f := &a.fast
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jar = jarPath
	return a.connectFastUI(ctx)
}

// Caller holds fast.mu. Keep startup bounded even for callers without a deadline.
func (a *Adapter) connectFastUI(ctx context.Context) error {
	f := &a.fast
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := a.startFastUI(ctx)
	if err == nil && f.control {
		// Retrieve the per-process control key only through scoped adb.
		var data []byte
		data, err = a.adb(ctx, "exec-out", "cat", "/data/local/tmp/clivm-fastui.key")
		if err == nil {
			f.key = strings.TrimSpace(string(data))
			if len(f.key) != 36 || strings.ContainsAny(f.key, "\r\n") {
				f.key = ""
				err = errors.New("invalid FastUI control key")
			}
		}
	}
	if err != nil {
		a.removeForward(context.WithoutCancel(ctx))
		f.retryAfter = time.Now().Add(5 * time.Second)
	}
	return err
}

func (a *Adapter) startFastUI(ctx context.Context) error {
	f := &a.fast
	if f.port == "" {
		out, err := a.adb(ctx, "forward", "tcp:0", "tcp:17733")
		if err != nil {
			return err
		}
		port, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 16)
		if err != nil || port == 0 {
			return errors.New("invalid FastUI forward port")
		}
		f.port = strconv.FormatUint(port, 10)
		f.client = &http.Client{
			Transport:     &http.Transport{IdleConnTimeout: 10 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if f.healthy(ctx) {
		return nil
	}
	if f.jar == "" {
		return errors.New("missing FastUI jar")
	}
	// The previous launch left the jar read-only.
	if _, err := a.adb(ctx, "shell", "rm", "-f", guestJar); err != nil {
		return err
	}
	if _, err := a.adb(ctx, "push", f.jar, guestJar); err != nil {
		return err
	}
	// Finish chmod in the foreground. With "chmod && nohup ... &", Android's
	// shell backgrounds the whole list and holds adb open until the server exits.
	const start = "chmod 444 " + guestJar + " || exit 1; CLASSPATH=" + guestJar +
		" nohup app_process /system/bin com.clivm.fastui.Server --port 17733 </dev/null >/data/local/tmp/clivm-fastui.err 2>&1 &"
	if _, err := a.adb(ctx, "shell", start); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("FastUI startup: %w", ctx.Err())
		case <-time.After(40 * time.Millisecond):
			if f.healthy(ctx) {
				return nil
			}
		}
	}
}

func (a *Adapter) removeForward(ctx context.Context) error {
	f := &a.fast
	if f.port == "" {
		return nil
	}
	if f.key != "" {
		f.request(ctx, http.MethodPost, "/release")
	}
	f.client.CloseIdleConnections()
	f.control, f.key = false, ""
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := a.adb(ctx, "forward", "--remove", "tcp:"+f.port)
	f.port, f.client = "", nil
	return err
}

func (a *Adapter) DisableFastUI(ctx context.Context) error {
	a.fast.mu.Lock()
	defer a.fast.mu.Unlock()
	a.fast.jar = ""
	return a.removeForward(ctx)
}

// Caller holds fast.mu until any fallback completes. Android permits only
// one UiAutomation service, so release it before running uiautomator.
func (a *Adapter) fastDump(ctx context.Context) []byte {
	f := &a.fast
	if f.port == "" {
		if f.jar == "" || time.Now().Before(f.retryAfter) || a.connectFastUI(ctx) != nil {
			return nil
		}
	}
	data, err := f.request(ctx, http.MethodGet, "/dump")
	if err != nil {
		if ctx.Err() == nil {
			a.removeForward(ctx)
		}
		return nil
	}
	return data
}

func (a *Adapter) tap(ctx context.Context, x, y int) error {
	f := &a.fast
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.key != "" {
		// Never retry a tap after an uncertain acknowledgement.
		_, err := f.request(ctx, http.MethodPost, fmt.Sprintf("/tap/%d/%d", x, y))
		if err != nil && ctx.Err() == nil {
			a.removeForward(ctx)
		}
		return err
	}
	_, err := a.adb(ctx, "shell", "input", "tap", strconv.Itoa(x), strconv.Itoa(y))
	return err
}
