package android

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

func TestFastUI(t *testing.T) {
	var started atomic.Bool
	var dumps, health, taps atomic.Int32
	var releasedAt atomic.Pointer[time.Time]
	key := strings.Repeat("x", 36)
	const xml = `<hierarchy rotation="0"><node class="Button" text="A &amp; B" clickable="true" enabled="true" bounds="[1,2][11,12]"/></hierarchy>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.Header.Get("X-Clivm-Key") != key {
			t.Error("missing control key")
		}
		switch r.URL.Path {
		case "/tap/6/7":
			taps.Add(1)
			// A busy app can take its touch well after 300 ms.
			time.Sleep(500 * time.Millisecond)
		case "/release":
			now := time.Now()
			releasedAt.Store(&now)
		case "/health":
			health.Add(1)
			w.Header().Set("X-Clivm-Control", "1")
			fmt.Fprintf(w, `{"ok":%t,"sdk":35}`, started.Load())
		case "/dump":
			switch dumps.Add(1) {
			case 1:
				// The guest may need all 25 retries before its first window.
				time.Sleep(500 * time.Millisecond)
				fmt.Fprint(w, xml)
			case 3:
				fmt.Fprint(w, "<hierarchy><node>")
			case 4:
				http.Error(w, "offline", 503)
			default:
				fmt.Fprint(w, xml)
			}
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	t.Setenv("CLIVM_ANDROID_FASTUI_JAR", "agent.jar")
	a, err := NewAdapter("emulator-5554", "dev.demo")
	if err != nil {
		t.Fatal(err)
	}
	var forwards, removes, unlinks, pushes, starts, slow int
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || args[0] != "-s" || args[1] != "emulator-5554" {
			t.Fatal(bin, args)
		}
		cmd := strings.Join(args[2:], " ")
		switch {
		case cmd == "forward tcp:0 tcp:17733":
			forwards++
			return []byte(port + "\n"), nil
		case cmd == "exec-out cat /data/local/tmp/clivm-fastui.key":
			return []byte(key), nil
		case cmd == "shell rm -f "+guestJar:
			unlinks++
		case cmd == "push agent.jar "+guestJar:
			pushes++
			if unlinks != pushes {
				t.Fatal("push without removing read-only jar")
			}
		case strings.HasPrefix(cmd, "shell chmod 444 "+guestJar+" || exit 1; CLASSPATH="+guestJar) &&
			strings.Contains(cmd, "app_process /system/bin com.clivm.fastui.Server --port 17733") &&
			strings.HasSuffix(cmd, "</dev/null >/data/local/tmp/clivm-fastui.err 2>&1 &"):
			starts++
			started.Store(true)
		case cmd == "forward --remove tcp:"+port:
			removes++
		case cmd == "exec-out uiautomator dump --compressed /dev/tty":
			slow++
			released := releasedAt.Swap(nil)
			if released == nil || time.Since(*released) < 80*time.Millisecond {
				t.Fatal("fallback before UiAutomation release grace period")
			}
			return []byte("<hierarchy/>"), nil
		default:
			t.Fatal(cmd)
		}
		return nil, nil
	}
	for i, want := range []int{1, 1, 0, 0, 1} {
		s, err := a.InspectUI(t.Context(), 7, p.UIQuery{Interactive: true})
		if err != nil || s.Epoch != 7 || len(s.Nodes) != want || want == 1 && s.Nodes[0].Name != "A & B" {
			t.Fatal(i, s, err)
		}
	}
	if _, err := a.PerformAction(t.Context(), 7, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: "@e1"}}); err != nil || taps.Load() != 1 {
		t.Fatal(taps.Load(), err)
	}
	if err := a.DisableFastUI(t.Context()); err != nil {
		t.Fatal(err)
	}
	if forwards != 2 || removes != 2 || unlinks != 1 || pushes != 1 || starts != 1 || health.Load() != 3 || slow != 2 {
		t.Fatal(forwards, removes, unlinks, pushes, starts, health.Load(), slow)
	}
}

func TestFastUIGuards(t *testing.T) {
	a := Adapter{Serial: "emulator-5554"}
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if a.Serial != "emulator-5554" || bin != "adb" || strings.Join(args, " ") != "-s emulator-5554 forward tcp:0 tcp:17733" {
			t.Fatal(bin, args)
		}
		return []byte("65536"), nil
	}
	if err := a.EnableFastUI(t.Context(), "agent.jar"); err == nil {
		t.Fatal("accepted invalid port")
	}
	a.Serial = "invalid"
	if err := a.EnableFastUI(t.Context(), "agent.jar"); !errors.Is(err, ErrNonEmulatorSerialRefused) {
		t.Fatal(err)
	}
}

func TestLegacyDump(t *testing.T) {
	const tree = `<hierarchy><node text="A &amp; B" clickable="true" bounds="[1,2][11,12]"/></hierarchy>`
	const noisy = "warning\r\n<?xml version='1.0'?>\n" + tree + "UI hierchary dumped to: /dev/tty\n"
	want, err := ParseUI([]byte(tree), 7, p.UIQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tty string
		err       error
		file      bool
	}{
		{"prefix and suffix", noisy, nil, false},
		{"idle timeout", "ERROR: could not get idle state\n", nil, true},
		{"killed", "Killed \n", nil, true},
		{"truncated", "<hierarchy><node>", nil, true},
		{"command failed", "", errors.New("tty unavailable"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			a := Adapter{Serial: "emulator-5554"}
			a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
				if bin != "adb" || strings.Join(args[:3], " ") != "-s emulator-5554 exec-out" {
					t.Fatal(bin, args)
				}
				calls++
				if calls == 1 {
					if strings.Join(args[3:], " ") != "uiautomator dump --compressed /dev/tty" {
						t.Fatal(args)
					}
					return []byte(tc.tty), tc.err
				}
				if !tc.file || calls != 2 || len(args) != 6 || args[3] != "sh" || args[4] != "-c" ||
					!strings.Contains(args[5], "mktemp /sdcard/") || !strings.Contains(args[5], `trap 'rm "$dump"' EXIT`) ||
					!strings.Contains(args[5], `uiautomator dump --compressed "$dump" && cat "$dump"`) {
					t.Fatal(args)
				}
				return []byte("UI hierchary dumped to: /sdcard/window_dump.123\n" + tree), nil
			}
			got, err := a.InspectUI(t.Context(), 7, p.UIQuery{FindText: "A & B"})
			if err != nil || got.Revision != want.Revision || got.Epoch != 7 || got.ReturnedNodes != 1 ||
				got.Nodes[0].Name != "A & B" || (calls == 2) != tc.file {
				t.Fatal(got, err, calls)
			}
		})
	}
}

func TestLegacyDumpErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	a := Adapter{Serial: "emulator-5554", Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls++
		switch calls {
		case 1:
			return []byte("Killed \n"), nil
		case 2:
			return []byte("ERROR: could not get idle state\n"), nil
		default:
			cancel()
			return nil, errors.New("interrupted")
		}
	}}
	_, err := a.InspectUI(ctx, 1, p.UIQuery{})
	if err == nil || !strings.Contains(err.Error(), "Killed") || !strings.Contains(err.Error(), "could not get idle state") {
		t.Fatal(err)
	}
	if _, err := a.InspectUI(ctx, 1, p.UIQuery{}); !errors.Is(err, context.Canceled) || calls != 3 {
		t.Fatal(err, calls)
	}
}

// This measures the host HTTP + XML path only, excluding guest traversal and adb.
func BenchmarkFastUIHost(b *testing.B) {
	const node = `<node class="Button" text="Go" content-desc="" resource-id="dev.demo:id/go" package="dev.demo" enabled="true" focused="false" checked="false" checkable="false" clickable="true" long-clickable="false" scrollable="false" visible-to-user="true" bounds="[1,2][11,12]"/>`
	tree := []byte(`<hierarchy rotation="0">` + strings.Repeat(node, 100) + "</hierarchy>")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			fmt.Fprint(w, `{"ok":true,"sdk":35}`)
			return
		}
		w.Write(tree)
	}))
	defer server.Close()
	a := Adapter{Serial: "emulator-5554", Run: func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || strings.Join(args, " ") != "-s emulator-5554 forward tcp:0 tcp:17733" {
			b.Fatal(bin, args)
		}
		return []byte(strings.TrimPrefix(server.URL, "http://127.0.0.1:")), nil
	}}
	if err := a.EnableFastUI(b.Context(), ""); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		s, err := a.InspectUI(b.Context(), 1, p.UIQuery{})
		if err != nil || s.ReturnedNodes != 100 {
			b.Fatal(s, err)
		}
	}
}
