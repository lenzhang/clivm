package darwin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// PreparedFile records in a VZ template what clivm template prepare did,
// including the guest account it created.
const PreparedFile = "clivm-prepared.json"

// HelperPath is where setup.sh installs the guest helper. The TCC grants
// name this path.
const HelperPath = "/usr/local/bin/clivm-macos-helper"

// PreparedRecord is the content of PreparedFile. The file is private to the
// host user: it holds the guest account's password.
type PreparedRecord struct {
	PreparedAt    time.Time `json:"prepared_at"`
	User          string    `json:"user"`
	Password      string    `json:"password"`
	OSVersion     string    `json:"os_version,omitempty"`
	OSBuild       string    `json:"os_build,omitempty"`
	HelperVersion string    `json:"helper_version,omitempty"`
	HelperSHA256  string    `json:"helper_sha256"`
	TCC           []string  `json:"tcc"`
	Verified      bool      `json:"verified"`
	ClockSkewMS   int64     `json:"clock_skew_ms"`
	// TimeZone is the host's time zone, which setup gave the guest.
	TimeZone string `json:"time_zone,omitempty"`
}

// ReadPrepared returns the record of a template that clivm template
// prepare wrote, or nil.
func ReadPrepared(dir string) *PreparedRecord {
	data, err := os.ReadFile(filepath.Join(dir, PreparedFile))
	if err != nil {
		return nil
	}
	var r PreparedRecord
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// PrepareSpec describes one run of PrepareMacOS.
type PrepareSpec struct {
	// IPSW installs macOS from this restore image into Output.
	IPSW string
	// Source is a VZ bundle to start from instead: a fresh install that has
	// never booted, or a template an earlier prepare wrote. It is only read.
	Source string
	// Output is the new template directory. It must not exist.
	Output string
	// DiskGiB sizes a new disk. Zero means 64.
	DiskGiB int
	// Runner is clivm-vz-runner, signed with the virtualization entitlement.
	Runner string
	// Helper is clivm-macos-helper built for the guest.
	Helper string
	// Setup is setup.sh, which installs the helper as root.
	Setup []byte
	// User names the account created on first boot. Zero means "clivm".
	User string
	// Timeout bounds the whole run. Zero means 90 minutes.
	Timeout time.Duration
	// DiagnosticsDir keeps the screen when a step fails.
	DiagnosticsDir string
	Progress       func(string)
}

// PrepareReport describes a prepared template.
type PrepareReport struct {
	Template    string            `json:"template"`
	OSVersion   string            `json:"os_version,omitempty"`
	OSBuild     string            `json:"os_build,omitempty"`
	User        string            `json:"user"`
	Verified    bool              `json:"verified"`
	ClockSkewMS int64             `json:"clock_skew_ms"`
	TCC         []string          `json:"tcc"`
	Screenshot  string            `json:"screenshot,omitempty"`
	Notes       map[string]string `json:"notes,omitempty"`
	Seconds     int               `json:"seconds"`
}

// TCCServices are granted to the helper. Accessibility reads other apps'
// UI trees; PostEvent posts input; ScreenCapture is the fallback capture;
// AllFiles and AppBundles let it reset app data and replace app bundles.
var TCCServices = []string{
	"kTCCServiceAccessibility", "kTCCServicePostEvent", "kTCCServiceScreenCapture",
	"kTCCServiceSystemPolicyAllFiles", "kTCCServiceSystemPolicyAppBundles", "kTCCServiceSystemPolicyAppData",
}

const prepareID = "prepare"

// PrepareMacOS makes a VZ template clivmd can run, without a person at
// the console. A fresh install creates its user on first boot through
// Virtualization's guest provisioning (macOS 27 guests and hosts), which
// skips Setup Assistant and turns on automatic login and Remote Login.
// Over SSH it installs the guest helper with setup.sh, shuts down and
// grants the helper's TCC permissions in the powered-off disk. Then it
// boots a clone the way clivmd does and runs the restore barrier.
func PrepareMacOS(ctx context.Context, spec PrepareSpec) (report *PrepareReport, err error) {
	start := time.Now()
	say := spec.Progress
	if say == nil {
		say = func(string) {}
	}
	if spec.Timeout == 0 {
		spec.Timeout = 90 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	if (spec.IPSW == "") == (spec.Source == "") {
		return nil, errors.New("prepare needs either an IPSW or a source bundle")
	}
	if _, err := os.Lstat(spec.Output); err == nil {
		return nil, fmt.Errorf("%s already exists", spec.Output)
	}
	for _, f := range []string{spec.Runner, spec.Helper} {
		if _, err := os.Stat(f); err != nil {
			return nil, err
		}
	}
	if len(spec.Setup) == 0 {
		return nil, errors.New("missing setup.sh")
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(spec.Output)
		}
	}()

	var record *PreparedRecord
	source := spec.Source
	if spec.IPSW != "" {
		installed, reused, err := installBundle(ctx, spec, say)
		if err != nil {
			return nil, err
		}
		if reused {
			say("Using the macOS install in " + installed)
		}
		source = installed
	} else {
		if !IsVZBundle(spec.Source) {
			return nil, fmt.Errorf("%s is not a VZ macOS bundle", spec.Source)
		}
		record = ReadPrepared(spec.Source)
	}
	say("Cloning " + source)
	if err := cloneBundle(ctx, source, spec.Output); err != nil {
		return nil, err
	}
	var provision *Provisioning
	if record == nil {
		user := firstNonEmpty(spec.User, "clivm")
		password, err := randomPassword()
		if err != nil {
			return nil, err
		}
		record = &PreparedRecord{User: user, Password: password}
		provision = &Provisioning{User: user, FullName: "CLIVM", Password: password, AutoLogin: true, RemoteLogin: true}
	}
	runner := &ProcessRunner{Binary: spec.Runner, CPUs: 4, MemoryMiB: 8192, Display: "1440x900@80", StartTimeout: 3 * time.Minute, LogDir: spec.DiagnosticsDir}
	var bridge apple.GuestBridge
	diag := func(step string) string {
		if spec.DiagnosticsDir == "" || bridge.Dial == nil {
			return ""
		}
		shot, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		data, err := GuestScreen(shot, bridge)
		cancel()
		if err != nil {
			return ""
		}
		_ = os.MkdirAll(spec.DiagnosticsDir, 0700)
		path := filepath.Join(spec.DiagnosticsDir, filepath.Base(spec.Output)+"-"+step+".png")
		if os.WriteFile(path, data, 0600) != nil {
			return ""
		}
		return "\n  screen: " + path
	}
	if provision != nil {
		say("Booting with guest provisioning: user " + record.User + ", automatic login and Remote Login")
	} else {
		say("Booting " + spec.Source + " as " + record.User)
	}
	bridge, err = runner.StartWithOptions(ctx, prepareID, spec.Output, VZStartOptions{Provision: provision})
	if err != nil {
		return nil, err
	}
	defer runner.Stop(context.WithoutCancel(ctx), prepareID)

	ip, err := waitForSSH(ctx, runner.MAC(prepareID), say)
	if err != nil {
		return nil, fmt.Errorf("%w%s", err, diag("ssh"))
	}
	ssh := &sshSession{host: ip, user: record.User, password: record.Password}
	defer ssh.close()
	say("Installing the guest helper over SSH at " + ip)
	record.TimeZone = hostTimeZone()
	if err := installHelper(ctx, ssh, spec, record.TimeZone); err != nil {
		return nil, fmt.Errorf("%w%s", err, diag("setup"))
	}
	var version struct {
		Version string `json:"version"`
		OS      string `json:"os"`
	}
	if err := callUntil(ctx, bridge, 2*time.Minute, "GET", "/version", &version); err != nil {
		return nil, fmt.Errorf("the helper did not answer on vsock port %d after setup: %w%s", GuestHelperPort, err, diag("helper"))
	}
	record.HelperVersion = version.Version
	if out, err := ssh.run(ctx, nil, "sw_vers -productVersion; sw_vers -buildVersion"); err != nil {
		say("Could not read the guest's macOS version: " + err.Error())
	} else if lines := strings.Fields(out); len(lines) == 2 {
		record.OSVersion, record.OSBuild = lines[0], lines[1]
	}
	powerOff(ctx, runner, ssh, record.Password, say)

	say("Granting the helper's TCC permissions in the powered-off disk")
	if err := GrantTCC(ctx, filepath.Join(spec.Output, BundleDisk), record.User, HelperPath, TCCServices); err != nil {
		return nil, err
	}
	record.TCC = TCCServices

	say("Booting the template once more so the helper clears first-login prompts")
	cleared, err := settleTemplate(ctx, runner, spec, record, say)
	if err != nil {
		return nil, err
	}
	sum, err := fileSHA256(spec.Helper)
	if err != nil {
		return nil, err
	}
	record.HelperSHA256 = sum
	record.PreparedAt = time.Now().UTC()
	if err := writeRecord(spec.Output, record); err != nil {
		return nil, err
	}
	keep = true

	report = &PrepareReport{Template: spec.Output, OSVersion: record.OSVersion, OSBuild: record.OSBuild, User: record.User, TCC: record.TCC,
		Notes: map[string]string{}}
	if spec.IPSW != "" {
		report.Notes["install"] = source + " keeps the fresh install for the next prepare from this restore image. Delete it to free space"
	}
	if len(cleared) > 0 {
		report.Notes["first-login"] = "the helper cleared: " + strings.Join(cleared, "; ")
	}
	say("Booting a clone of the template the way clivmd does")
	shot := ""
	if spec.DiagnosticsDir != "" {
		shot = filepath.Join(spec.DiagnosticsDir, filepath.Base(spec.Output)+"-verify.png")
	}
	skew, verr := verifyTemplate(ctx, spec, shot)
	if verr == nil {
		report.Verified, report.ClockSkewMS = true, skew
		record.Verified, record.ClockSkewMS = true, skew
		if shot != "" {
			report.Screenshot = shot
		}
	} else {
		report.Notes["verify"] = verr.Error()
		verr = fmt.Errorf("%s was built but failed its verification boot. It is kept for inspection and marked unverified; remove it before preparing again under that name: %w", spec.Output, verr)
	}
	if err := writeRecord(spec.Output, record); err != nil {
		return report, err
	}
	report.Seconds = int(time.Since(start).Seconds())
	return report, verr
}

// powerOff shuts the guest down from inside, which flushes its disk, and
// waits for the VM to stop.
func powerOff(ctx context.Context, runner *ProcessRunner, ssh *sshSession, password string, say func(string)) {
	say("Shutting the guest down")
	_, _ = ssh.run(ctx, []byte(password+"\n"), "sudo -S -p '' /sbin/shutdown -h now")
	stopped, stop := context.WithTimeout(ctx, 3*time.Minute)
	err := runner.Wait(stopped, prepareID)
	stop()
	if err != nil {
		say("The guest did not power off in 3 minutes; stopping it")
		_ = runner.Stop(ctx, prepareID)
	}
}

// settleTemplate boots the template once with its permissions in place.
// macOS shows a few things on the first login that only a person would
// clear: the confirmation that the helper may capture the screen, and
// banners such as App Background Activity that come back at every login
// until closed. The helper clears them here, so clones start with a clear
// screen. It returns what was cleared.
func settleTemplate(ctx context.Context, runner *ProcessRunner, spec PrepareSpec, record *PreparedRecord, say func(string)) ([]string, error) {
	bridge, err := runner.StartWithOptions(ctx, prepareID, spec.Output, VZStartOptions{})
	if err != nil {
		return nil, err
	}
	defer runner.Stop(context.WithoutCancel(ctx), prepareID)
	diag := func(step string) string {
		if spec.DiagnosticsDir == "" {
			return ""
		}
		shot, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		data, err := GuestScreen(shot, bridge)
		cancel()
		if err != nil {
			return ""
		}
		_ = os.MkdirAll(spec.DiagnosticsDir, 0700)
		path := filepath.Join(spec.DiagnosticsDir, filepath.Base(spec.Output)+"-"+step+".png")
		if os.WriteFile(path, data, 0600) != nil {
			return ""
		}
		return "\n  screen: " + path
	}
	var reply barrierReply
	// A barrier that answers a prompt is often not the one that settles:
	// the prompt covered the canary. Keep what each one cleared.
	var cleared []string
	deadline := time.Now().Add(4 * time.Minute)
	for {
		call, cancel := context.WithTimeout(ctx, time.Minute)
		reply = barrierReply{}
		err = bridge.Call(call, "POST", "/barrier", apple.BarrierBody(), &reply)
		cancel()
		cleared = append(cleared, reply.ClearedPrompts...)
		if err == nil && reply.settled() {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New(firstNonEmpty(reply.FailureReason, "the helper's barrier did not pass"))
			}
			return nil, fmt.Errorf("the template's first boot with its permissions: %w%s", err, diag("settle"))
		}
		time.Sleep(time.Second)
	}
	if reply.FailureReason != "" {
		return nil, fmt.Errorf("the template's first boot with its permissions: %s%s", reply.FailureReason, diag("settle"))
	}
	// Banners arrive a few seconds into the login session.
	for range 5 {
		time.Sleep(2 * time.Second)
		var more struct {
			Cleared []string `json:"cleared"`
		}
		if err := bridge.Call(ctx, "POST", "/prompts/clear", nil, &more); err == nil {
			cleared = append(cleared, more.Cleared...)
		}
	}
	ip, err := waitForSSH(ctx, runner.MAC(prepareID), say)
	if err != nil {
		return nil, fmt.Errorf("%w%s", err, diag("settle-ssh"))
	}
	ssh := &sshSession{host: ip, user: record.User, password: record.Password}
	defer ssh.close()
	powerOff(ctx, runner, ssh, record.Password, say)
	return cleared, nil
}

func writeRecord(dir string, r *PreparedRecord) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, PreparedFile), data, 0600)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func randomPassword() (string, error) {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 20)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		b[i] = alphabet[n.Int64()]
	}
	return string(b), nil
}

// InstallsDir holds fresh macOS installs, one per restore image, next to
// the templates. They never boot: prepare clones them, so a failed prepare
// can run again without installing again.
const InstallsDir = ".installs"

const installedMarker = "installed"

// installBundle installs the restore image once into the templates'
// .installs directory and returns that bundle.
func installBundle(ctx context.Context, spec PrepareSpec, say func(string)) (dir string, reused bool, err error) {
	name := strings.TrimSuffix(filepath.Base(spec.IPSW), filepath.Ext(spec.IPSW))
	gib := spec.DiskGiB
	if gib == 0 {
		gib = 64
	}
	dir = filepath.Join(filepath.Dir(spec.Output), InstallsDir, fmt.Sprintf("%s-%dg", name, gib))
	if _, err := os.Stat(filepath.Join(dir, installedMarker)); err == nil && IsVZBundle(dir) {
		return dir, true, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return "", false, err
	}
	say("Installing macOS from " + spec.IPSW + " (a few minutes)")
	cmd := exec.CommandContext(ctx, spec.Runner, "install", "--ipsw", spec.IPSW, "--bundle", dir, "--disk-gib", strconv.Itoa(gib))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	scanner := bufio.NewScanner(out)
	for scanner.Scan() {
		var event struct {
			Event, Build, Version string
			Percent               int
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch {
		case event.Event == "install":
			say(fmt.Sprintf("Installing macOS %s (%s)", event.Version, event.Build))
		case event.Event == "progress" && event.Percent%10 == 0 && event.Percent > 0:
			say(fmt.Sprintf("Install %d%%", event.Percent))
		}
	}
	if err := cmd.Wait(); err != nil {
		os.RemoveAll(dir)
		return "", false, fmt.Errorf("clivm-vz-runner install: %v%s", err, (&tail{buf: stderr.Bytes(), limit: 4096}).suffix())
	}
	return dir, false, os.WriteFile(filepath.Join(dir, installedMarker), []byte(spec.IPSW+"\n"), 0600)
}

// cloneBundle copies a bundle's four files with APFS clonefile, or plainly
// across volumes.
func cloneBundle(ctx context.Context, src, dst string) error {
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	for _, name := range []string{BundleDisk, BundleAux, BundleModel, BundleIdentity} {
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		if exec.CommandContext(ctx, "/bin/cp", "-c", from, to).Run() == nil {
			continue
		}
		if out, err := exec.CommandContext(ctx, "/bin/cp", from, to).CombinedOutput(); err != nil {
			return fmt.Errorf("copy %s: %w: %s", name, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// LeaseIP finds the address the host's DHCP server gave mac, from
// /var/db/dhcpd_leases, which Virtualization's NAT uses.
func LeaseIP(leases []byte, mac string) string {
	want, ok := normalizeMAC(mac)
	if !ok {
		return ""
	}
	var ip, hw string
	found := ""
	for _, line := range strings.Split(string(leases), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "{":
			ip, hw = "", ""
		case strings.HasPrefix(line, "ip_address="):
			ip = strings.TrimPrefix(line, "ip_address=")
		case strings.HasPrefix(line, "hw_address="):
			hw = strings.TrimPrefix(line, "hw_address=")
			if i := strings.Index(hw, ","); i >= 0 {
				hw = hw[i+1:]
			}
		case line == "}":
			if got, ok := normalizeMAC(hw); ok && got == want && ip != "" {
				// The file lists the newest lease first.
				if found == "" {
					found = ip
				}
			}
		}
	}
	return found
}

func normalizeMAC(mac string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(mac), ":")
	if len(parts) != 6 {
		return "", false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 16, 8)
		if err != nil {
			return "", false
		}
		parts[i] = fmt.Sprintf("%02x", n)
	}
	return strings.Join(parts, ":"), true
}

func waitForSSH(ctx context.Context, mac string, say func(string)) (string, error) {
	if mac == "" {
		return "", errors.New("the runner reported no MAC address")
	}
	deadline := time.Now().Add(15 * time.Minute)
	ip := ""
	for announced := false; time.Now().Before(deadline); {
		if ip == "" {
			if leases, err := os.ReadFile("/var/db/dhcpd_leases"); err == nil {
				ip = LeaseIP(leases, mac)
			}
		}
		if ip != "" {
			if !announced {
				say("The guest got " + ip + "; waiting for SSH")
				announced = true
			}
			conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(ip, "22"))
			if err == nil {
				conn.Close()
				return ip, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if ip == "" {
		return "", fmt.Errorf("the guest never took a DHCP lease for %s in 15 minutes", mac)
	}
	return "", fmt.Errorf("SSH on %s never answered in 15 minutes: guest provisioning needs a macOS 27 guest", ip)
}

// sshSession runs commands as the guest user with password authentication
// through SSH_ASKPASS, so no terminal is needed.
type sshSession struct {
	host, user, password string
	askpass              string
}

func (s *sshSession) command(ctx context.Context, remote string) (*exec.Cmd, error) {
	if s.askpass == "" {
		f, err := os.CreateTemp("", "clivm-askpass-*")
		if err != nil {
			return nil, err
		}
		io.WriteString(f, "#!/bin/sh\nprintf '%s\\n' \"$CLIVM_GUEST_PASSWORD\"\n")
		f.Close()
		if err := os.Chmod(f.Name(), 0700); err != nil {
			return nil, err
		}
		s.askpass = f.Name()
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/ssh", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR", "-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password,keyboard-interactive",
		"-o", "ConnectTimeout=10", "-o", "NumberOfPasswordPrompts=1", s.user+"@"+s.host, remote)
	cmd.Env = append(os.Environ(), "SSH_ASKPASS="+s.askpass, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=none", "CLIVM_GUEST_PASSWORD="+s.password)
	return cmd, nil
}

func (s *sshSession) run(ctx context.Context, stdin []byte, remote string) (string, error) {
	cmd, err := s.command(ctx, remote)
	if err != nil {
		return "", err
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("ssh %s: %w: %s", remote, err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func (s *sshSession) copy(ctx context.Context, local, remote string, mode os.FileMode) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd, err := s.command(ctx, fmt.Sprintf("cat > %s && chmod %o %s", remote, mode, remote))
	if err != nil {
		return err
	}
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy %s: %w: %s", filepath.Base(local), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *sshSession) close() {
	if s.askpass != "" {
		os.Remove(s.askpass)
		s.askpass = ""
	}
}

// installHelper runs setup.sh in the guest, which installs the helper and
// gives the guest the time zone zone, if it is not empty.
func installHelper(ctx context.Context, ssh *sshSession, spec PrepareSpec, zone string) error {
	const seed = "/tmp/clivm-seed"
	if _, err := ssh.run(ctx, nil, "rm -rf "+seed+" && mkdir -m 700 "+seed); err != nil {
		return err
	}
	setup, err := os.CreateTemp("", "clivm-setup-*.sh")
	if err != nil {
		return err
	}
	defer os.Remove(setup.Name())
	if _, err := setup.Write(spec.Setup); err != nil {
		return err
	}
	setup.Close()
	if err := ssh.copy(ctx, spec.Helper, seed+"/clivm-macos-helper", 0755); err != nil {
		return err
	}
	if err := ssh.copy(ctx, setup.Name(), seed+"/setup.sh", 0700); err != nil {
		return err
	}
	if _, err := ssh.run(ctx, []byte(ssh.password), "umask 077; cat > "+seed+"/password"); err != nil {
		return err
	}
	// hostTimeZone allows only letters, digits and _+-/, so the name
	// needs no quoting.
	out, err := ssh.run(ctx, []byte(ssh.password+"\n"), fmt.Sprintf("sudo -S -p '' /bin/sh %s/setup.sh %s %s %s; rc=$?; rm -rf %s; exit $rc", seed, seed, ssh.user, zone, seed))
	if err != nil {
		return fmt.Errorf("setup.sh failed: %w", err)
	}
	if !strings.Contains(out, "clivm-macos-helper") {
		return fmt.Errorf("setup.sh did not report the helper version: %s", strings.TrimSpace(out))
	}
	return nil
}

var zoneName = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$`)

// hostTimeZone names the host's time zone, such as Asia/Singapore, from TZ
// or /etc/localtime. It returns "" for a zone without such a name.
func hostTimeZone() string {
	zone := time.Local.String()
	if zone == "Local" {
		link, err := os.Readlink("/etc/localtime")
		if err != nil {
			return ""
		}
		_, zone, _ = strings.Cut(link, "zoneinfo/")
	}
	zone = strings.TrimPrefix(zone, ":")
	if !zoneName.MatchString(zone) || strings.Contains(zone, "..") {
		return ""
	}
	return zone
}

// callUntil retries a guest call until the helper answers.
func callUntil(ctx context.Context, bridge apple.GuestBridge, limit time.Duration, method, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		err := bridge.Call(ctx, method, path, nil, out)
		if err == nil || !guestUnreachable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// verifyTemplate boots a clone of the template with a fresh machine
// identity, as clivmd does, runs the restore barrier and checks that the
// helper holds its permissions.
func verifyTemplate(ctx context.Context, spec PrepareSpec, screenshot string) (int64, error) {
	work, err := os.MkdirTemp(filepath.Dir(spec.Output), ".verify-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)
	runner := &ProcessRunner{Binary: spec.Runner, CPUs: 4, MemoryMiB: 8192, Display: "1440x900@80", FreshIdentity: true, StartTimeout: 3 * time.Minute, LogDir: spec.DiagnosticsDir}
	vz := NewVZProvider(runner)
	vz.Template = spec.Output
	vz.DiagnosticsDir = spec.DiagnosticsDir
	vz.BarrierWait = 5 * time.Minute
	const id = "verify"
	if _, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: id, TemplateDir: spec.Output, WorkDir: work, Recipe: p.EnvironmentRecipe{Target: p.TargetMacOS}}); err != nil {
		return 0, err
	}
	defer vz.Destroy(context.WithoutCancel(ctx), id)
	if err := vz.Start(ctx, id); err != nil {
		return 0, err
	}
	report, err := vz.VerifyRestoreBarrier(ctx, id)
	if err != nil {
		return 0, err
	}
	bridge, err := vz.Bridge(id)
	if err != nil {
		return 0, err
	}
	var info struct {
		Accessibility bool `json:"accessibility"`
		Screen        bool `json:"screen_recording"`
	}
	if err := bridge.Call(ctx, "GET", "/version", nil, &info); err != nil {
		return 0, err
	}
	if !info.Accessibility {
		return 0, errors.New("the helper in the clone has no Accessibility permission")
	}
	if screenshot != "" {
		if data, _, _, err := vz.CaptureFrame(ctx, id); err == nil {
			_ = os.MkdirAll(filepath.Dir(screenshot), 0700)
			_ = os.WriteFile(screenshot, data, 0600)
		}
	}
	return report.ClockSkewMS, nil
}
