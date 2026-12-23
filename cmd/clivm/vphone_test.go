package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupPhone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLIVM_VPHONE_DIR", filepath.Join(dir, "phones"))
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(dir, "host.json"))
	tool := filepath.Join(dir, "VPhone.bundle", "Contents", "MacOS", "vphone-cli")
	if err := os.MkdirAll(filepath.Dir(tool), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, nil, 0700); err != nil {
		t.Fatal(err)
	}
	setup := func(args ...string) (string, int) {
		var out bytes.Buffer
		code := run(t.Context(), append([]string{"setup"}, args...), strings.NewReader(""), &out, &out)
		return out.String(), code
	}
	for _, path := range []string{dir, filepath.Join(dir, "VPhone.bundle"), tool} {
		out, code := setup("--target", "ios", "--vphone", path, "--dry-run")
		if code != 0 || !strings.Contains(out, "Setup ios (dry run)") || !strings.Contains(out, tool) || !strings.Contains(out, "Download iOS "+defaultPhoneVersion) {
			t.Error(path, code, out)
		}
	}
	if out, code := setup("--target", "ios", "--vphone", dir, "--dir", filepath.Join(dir, "other"), "--dry-run"); code != 0 || !strings.Contains(out, filepath.Join(dir, "other")) {
		t.Error(code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "phones")); !os.IsNotExist(err) {
		t.Error("a dry run made the library", err)
	}
	for _, c := range []struct{ want, args string }{
		{"--target ios", "--target android --vphone " + dir},
		{"require --vphone", "--target ios --ios-version 27.1"},
		{"belong together", "--target ios --iphone-ipsw a --vphone " + dir},
		{"exclude", "--target ios --iphone-ipsw a --cloudos-ipsw b --ios-version 27.1 --vphone " + dir},
		{"takes only", "--target ios --force --vphone " + dir},
		{"no such file", "--target ios --vphone " + dir + "/none"},
	} {
		if out, code := setup(strings.Fields(c.args)...); code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s, want %q", c.args, code, out, c.want)
		}
	}
}
