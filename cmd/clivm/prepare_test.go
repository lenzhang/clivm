package main

import (
	"bytes"
	"clivm/internal/upgrade"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGuestJSON(t *testing.T) {
	b, err := guestJSON(prepareOptions{appID: "com.demo", executable: `C:\Demo\Demo.exe`, roots: []string{"%APPDATA%/Demo"}})
	if err != nil || !strings.Contains(string(b), `"executable": "C:\\Demo\\Demo.exe"`) || !strings.Contains(string(b), `"roots": [`) {
		t.Fatal(string(b), err)
	}
	if b, err = guestJSON(prepareOptions{appID: "a", executable: `C:\A\a.exe`}); err != nil || !strings.Contains(string(b), `"roots": []`) {
		t.Fatal(string(b), err)
	}
	for _, o := range []prepareOptions{{}, {appID: "a"}, {appID: "a", executable: "a.exe"}, {appID: "a", executable: `C:\a`}} {
		if _, err := guestJSON(o); err == nil {
			t.Error("accepted", o)
		}
	}
	file := filepath.Join(t.TempDir(), "guest.json")
	os.WriteFile(file, []byte(`{"app_id":"x","executable":"C:\\X\\x.exe","roots":["r"]}`), 0600)
	if b, err = guestJSON(prepareOptions{json: file}); err != nil || !strings.Contains(string(b), `"app_id": "x"`) {
		t.Fatal(string(b), err)
	}
	if _, err = guestJSON(prepareOptions{json: file, appID: "y"}); err == nil {
		t.Fatal("accepted both")
	}
}

func TestTemplatePrepareArguments(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"template", "prepare", "--target", "linux", "--source", "x", "--name", "y"}, "--target windows"},
		{[]string{"template", "prepare", "--target", "macos", "--source", "x", "--name", "y", "--out", root}, "is not a VZ macOS bundle"},
		{[]string{"template", "prepare", "--target", "macos", "--name", "y", "--out", root}, "give one of --ipsw FILE, --download or --source BUNDLE"},
		{[]string{"template", "prepare", "--target", "macos", "--ipsw", "x.ipsw", "--source", "b", "--name", "y", "--out", root}, "give one of"},
		{[]string{"template", "prepare", "--target", "macos", "--ipsw", filepath.Join(root, "none.ipsw"), "--name", "y", "--out", root}, "is not a restore image file"},
		{[]string{"template", "prepare", "--target", "macos", "--ipsw", "x.ipsw", "--name", "a/b", "--out", root}, "--name NAME"},
		{[]string{"template", "prepare", "--target", "macos", "--download", "--app-id", "x", "--name", "y", "--out", root}, "are for Windows"},
		{[]string{"template", "prepare", "--target", "windows", "--name", "y", "--out", root}, "--source TEMPLATE"},
		{[]string{"template", "prepare", "--target", "windows", "--source", root, "--name", "y", "--out", root}, "is not a Windows template"},
	} {
		var out, stderr bytes.Buffer
		if code := run(t.Context(), tc.args, nil, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%v = %d %s", tc.args, code, &stderr)
		}
	}
}

func TestUseMacOSTemplateNote(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "macos")
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(dir, "host.json"))
	t.Setenv("CLIVM_UNIXNU_TEMPLATE_DIR", "")
	t.Setenv("CLIVM_MACOS_TEMPLATE_DIR", "")
	if note := useMacOSTemplateNote(out); note != "clivmd has no macOS template yet. To use this one, run clivm setup --target macos --dir "+out {
		t.Fatal(note)
	}
	t.Setenv("CLIVM_MACOS_TEMPLATE_DIR", filepath.Join(dir, "old"))
	if note := useMacOSTemplateNote(out); !strings.Contains(note, "from "+filepath.Join(dir, "old")+".") {
		t.Fatal(note)
	}
	t.Setenv("CLIVM_MACOS_TEMPLATE_DIR", out)
	if note := useMacOSTemplateNote(out); note != "" {
		t.Fatal(note)
	}
}

// A prepared template names the setup command unless clivmd uses it already.
func TestUseTemplateNote(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "win11-clivm")
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(dir, "host.json"))
	t.Setenv("CLIVM_QEMU_TEMPLATE_DIR", "")
	t.Setenv("CLIVM_WINDOWS_TEMPLATE_DIR", "")
	if note := useTemplateNote(out); !strings.Contains(note, "from the first Windows template it finds") || !strings.HasSuffix(note, "clivm setup --target windows --dir "+out) {
		t.Fatal(note)
	}
	t.Setenv("CLIVM_WINDOWS_TEMPLATE_DIR", filepath.Join(dir, "win11-arm64"))
	if note := useTemplateNote(out); !strings.Contains(note, "from "+filepath.Join(dir, "win11-arm64")+".") {
		t.Fatal(note)
	}
	t.Setenv("CLIVM_WINDOWS_TEMPLATE_DIR", out+"/")
	if note := useTemplateNote(out); note != "" {
		t.Fatal(note)
	}
}

func TestRestartLines(t *testing.T) {
	got := restartLines(upgrade.Report{RestartedDaemons: []string{"/a.sock"}, BusyDaemons: []upgrade.BusyDaemon{{Socket: "/b.sock", Sessions: 2}}}, "the saved configuration")
	want := []string{
		"Sent SIGTERM to idle clivmd at /a.sock. The next daemon command will start it with the saved configuration.",
		"Kept clivmd running at /b.sock (2 active sessions). Finish or stop those sessions, then restart clivmd to use the saved configuration.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}
