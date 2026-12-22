//go:build unix

package qemu

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAddDisplayClient(t *testing.T) {
	ours, theirs, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ours.Close()
	socket := socketServer(t, func(c net.Conn) {
		enc := json.NewEncoder(c)
		enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
		for _, want := range []string{"qmp_capabilities", "getfd", "add_client"} {
			buf, oob := make([]byte, 4096), make([]byte, 64)
			n, oobn, _, _, err := c.(*net.UnixConn).ReadMsgUnix(buf, oob)
			var r request
			if err != nil || json.Unmarshal(bytes.TrimSpace(buf[:n]), &r) != nil || r.Execute != want {
				t.Errorf("got %q %v, want %s", buf[:n], err, want)
				return
			}
			switch want {
			case "getfd":
				msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
				if err != nil || len(msgs) != 1 {
					t.Error("no file came with getfd", err)
					return
				}
				fds, _ := unix.ParseUnixRights(&msgs[0])
				f := os.NewFile(uintptr(fds[0]), "received")
				f.WriteString("hello")
				f.Close()
			case "add_client":
				if r.Arguments["protocol"] != "@dbus-display" || r.Arguments["fdname"] != "clivm-display" {
					t.Error(r.Arguments)
				}
			}
			enc.Encode(map[string]any{"id": r.ID, "return": map[string]any{}})
		}
	})
	c, err := DialQMP(t.Context(), socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.AddDisplayClient(t.Context(), theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := ours.Read(buf); err != nil || string(buf) != "hello" {
		t.Fatalf("%q %v", buf, err)
	}
}

func TestDisplayOption(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	for out, want := range map[string]string{"none dbus": "dbus,p2p=yes", "none cocoa": "none"} {
		bin := filepath.Join(dir, want)
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' "+out+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if got := DisplayOption(t.Context(), bin); got != want {
			t.Errorf("%s: got %s", out, got)
		}
	}
	if got := DisplayOption(t.Context(), filepath.Join(dir, "missing")); got != "none" {
		t.Error(got)
	}
}
