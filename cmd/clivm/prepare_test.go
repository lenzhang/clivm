package main

import (
	"bytes"
	"os"
	"path/filepath"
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
		{[]string{"template", "prepare", "--target", "macos", "--source", "x", "--name", "y"}, "--target windows"},
		{[]string{"template", "prepare", "--target", "windows", "--name", "y", "--out", root}, "--source TEMPLATE"},
		{[]string{"template", "prepare", "--target", "windows", "--source", root, "--name", "y", "--out", root}, "is not a Windows template"},
	} {
		var out, stderr bytes.Buffer
		if code := run(t.Context(), tc.args, nil, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%v = %d %s", tc.args, code, &stderr)
		}
	}
}
