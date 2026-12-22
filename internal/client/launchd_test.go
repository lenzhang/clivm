package client

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLaunchdJob(t *testing.T) {
	job := launchdJob("clivm.test", []string{"/a b/clivmd", "--socket", "/tmp/x&y.sock"},
		[]string{"PATH=/bin:/x", "CLIVM_QEMU_CPUS=6", "ANDROID_HOME=/sdk<1>", "API_TOKEN=secret", "broken"}, "/tmp", "/tmp/clivmd.log")
	var parsed struct {
		Strings []string `xml:"dict>array>string"`
		Dict    struct {
			Keys   []string `xml:"key"`
			Values []string `xml:"string"`
		} `xml:"dict>dict"`
	}
	if err := xml.Unmarshal(job, &parsed); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(parsed.Strings, "|"); got != "/a b/clivmd|--socket|/tmp/x&y.sock" {
		t.Error("arguments", got)
	}
	if got := strings.Join(parsed.Dict.Keys, "|") + "=" + strings.Join(parsed.Dict.Values, "|"); got != "PATH|CLIVM_QEMU_CPUS|ANDROID_HOME=/bin:/x|6|/sdk<1>" {
		t.Error("environment", got)
	}
	if !strings.Contains(string(job), "<key>ProcessType</key><string>Interactive</string>") {
		t.Error("the job must ask for an interactive priority")
	}
	if runtime.GOOS != "darwin" {
		return
	}
	file := filepath.Join(t.TempDir(), "job.plist")
	if err := os.WriteFile(file, job, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("plutil", "-lint", file).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}
