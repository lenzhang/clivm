package client

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// UseLaunchd starts clivmd through launchd on macOS. A program inherits the
// scheduling limit of what started it, and launchd puts a low one on every
// agent without a ProcessType. Under a terminal multiplexer started by such an
// agent, a busy host gives Windows guests 10 to 15 pictures per second instead
// of 57, and OpenHarmony guests 30 to 40. Only launchd can start a process
// without that limit.
var UseLaunchd bool

// launchdKeeps selects the variables that clivmd and its tools read. launchd
// shows the environment of a job to other programs of the user, so the rest
// of the shell environment stays out.
func launchdKeeps(name string) bool {
	switch name {
	case "PATH", "HOME", "LANG", "LC_ALL", "JAVA_HOME", "DEVELOPER_DIR":
		return true
	}
	for _, prefix := range []string{"CLIVM_", "ANDROID_", "DEVECO_", "OHOS_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func launchdJob(label string, args, environ []string, dir, logPath string) []byte {
	var b bytes.Buffer
	str := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return "<string>" + e.String() + "</string>"
	}
	b.WriteString(xml.Header + `<plist version="1.0"><dict>`)
	fmt.Fprintf(&b, "<key>Label</key>%s<key>ProcessType</key><string>Interactive</string><key>RunAtLoad</key><true/>", str(label))
	fmt.Fprintf(&b, "<key>WorkingDirectory</key>%s<key>StandardOutPath</key>%s<key>StandardErrorPath</key>%[2]s", str(dir), str(logPath))
	b.WriteString("<key>ProgramArguments</key><array>")
	for _, arg := range args {
		b.WriteString(str(arg))
	}
	b.WriteString("</array><key>EnvironmentVariables</key><dict>")
	for _, kv := range environ {
		if name, value, ok := strings.Cut(kv, "="); ok && launchdKeeps(name) {
			fmt.Fprintf(&b, "<key>%s</key>%s", name, str(value))
		}
	}
	b.WriteString("</dict></dict></plist>\n")
	return b.Bytes()
}

func startWithLaunchd(bin, socket, logPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if exec.CommandContext(ctx, "launchctl", "print", domain).Run() != nil {
		// Nobody is logged in at the screen.
		domain = fmt.Sprintf("user/%d", os.Getuid())
	}
	socket, err := filepath.Abs(socket)
	if err != nil {
		return err
	}
	// Each socket has its own daemon.
	label := fmt.Sprintf("clivm.clivmd.%08x", crc32.ChecksumIEEE([]byte(socket)))
	job := domain + "/" + label
	for {
		out, err := exec.CommandContext(ctx, "launchctl", "print", job).Output()
		if err != nil {
			break
		}
		if !bytes.Contains(out, []byte("\n\tstate = running")) {
			// launchd keeps the job of a daemon that has ended.
			_ = exec.CommandContext(ctx, "launchctl", "bootout", job).Run()
			break
		}
		// The previous daemon is still cleaning up, or it just came up.
		if conn, err := dialSocket(ctx, socket); err == nil {
			return conn.Close()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the previous clivmd is still stopping: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	dir := filepath.Dir(socket)
	file := filepath.Join(dir, "clivmd.plist")
	if err := os.WriteFile(file, launchdJob(label, []string{bin, "--socket", socket}, os.Environ(), dir, logPath), 0600); err != nil {
		return err
	}
	defer os.Remove(file)
	if out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, file).CombinedOutput(); err != nil {
		return fmt.Errorf("start clivmd with launchd: %w: %s. Run clivm setup --interactive-daemon=false to start it directly", err, bytes.TrimSpace(out))
	}
	return nil
}
