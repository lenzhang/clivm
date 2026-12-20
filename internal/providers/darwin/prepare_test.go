package darwin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLeaseIP(t *testing.T) {
	leases := []byte(`{
	name=colima
	ip_address=192.168.64.2
	hw_address=1,52:55:55:fd:1f:bf
	identifier=1,52:55:55:fd:1f:bf
	lease=0x6b27ce62
}
{
	name=clivm
	ip_address=192.168.64.9
	hw_address=1,4e:1f:0:2a:b:c
	identifier=1,4e:1f:0:2a:b:c
	lease=0x6b27ce70
}
{
	name=clivm
	ip_address=192.168.64.5
	hw_address=1,4e:1f:0:2a:b:c
	lease=0x6b27ce10
}
`)
	for mac, want := range map[string]string{"4e:1f:00:2a:0b:0c": "192.168.64.9", "4E:1F:0:2A:B:C": "192.168.64.9", "52:55:55:fd:1f:bf": "192.168.64.2", "aa:bb:cc:dd:ee:ff": "", "junk": ""} {
		if got := LeaseIP(leases, mac); got != want {
			t.Errorf("%s: got %q, want %q", mac, got, want)
		}
	}
}

func TestGrantTCC(t *testing.T) {
	db := filepath.Join(t.TempDir(), "TCC.db")
	// The access table as macOS 15 to 27 define it.
	schema := `CREATE TABLE access (service TEXT NOT NULL, client TEXT NOT NULL, client_type INTEGER NOT NULL,
		auth_value INTEGER NOT NULL, auth_reason INTEGER NOT NULL, auth_version INTEGER NOT NULL, csreq BLOB,
		policy_id INTEGER, indirect_object_identifier_type INTEGER, indirect_object_identifier TEXT NOT NULL DEFAULT 'UNUSED',
		indirect_object_code_identity BLOB, flags INTEGER, last_modified INTEGER NOT NULL DEFAULT (CAST(strftime('%s','now') AS INTEGER)),
		pid INTEGER, pid_version INTEGER, boot_uuid TEXT NOT NULL DEFAULT 'UNUSED', last_reminded INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (service, client, client_type, indirect_object_identifier));`
	if out, err := runSQLite(t, db, schema); err != nil {
		t.Fatal(err, out)
	}
	for range 2 {
		if err := grant(t.Context(), db, HelperPath, TCCServices); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runSQLite(t, db, "SELECT service, client_type, auth_value, csreq IS NULL FROM access ORDER BY service;")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != len(TCCServices) || lines[0] != "kTCCServiceAccessibility|1|2|1" {
		t.Fatal(out)
	}
}

func runSQLite(t *testing.T, db, sql string) (string, error) {
	t.Helper()
	out, err := execCommand("/usr/bin/sqlite3", db, sql)
	return string(out), err
}

var execCommand = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// Each SSH command after setup needs the askpass script again.
func TestSSHAskpassOutlivesClose(t *testing.T) {
	s := &sshSession{host: "192.0.2.1", user: "clivm", password: "pw"}
	for range 2 {
		cmd, err := s.command(t.Context(), "true")
		if err != nil {
			t.Fatal(err)
		}
		var askpass string
		for _, env := range cmd.Env {
			if v, ok := strings.CutPrefix(env, "SSH_ASKPASS="); ok {
				askpass = v
			}
		}
		run := exec.Command(askpass)
		run.Env = cmd.Env
		out, err := run.Output()
		if err != nil || string(out) != "pw\n" {
			t.Fatalf("askpass %s: %q %v", askpass, out, err)
		}
		s.close()
		if _, err := os.Stat(askpass); err == nil {
			t.Fatal("close kept the askpass script")
		}
	}
}

// A finished install is reused. One without its marker, from an install
// that stopped partway, is installed again.
func TestInstallBundleReusesFinishedInstall(t *testing.T) {
	root := t.TempDir()
	spec := PrepareSpec{IPSW: "/media/UniversalMac_27.3_26C62_Restore.ipsw", Output: filepath.Join(root, "macos"),
		Runner: filepath.Join(root, "no-runner")}
	dir := filepath.Join(root, InstallsDir, "UniversalMac_27.3_26C62_Restore-64g")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{BundleDisk, BundleAux, BundleModel, BundleIdentity} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	say := func(string) {}
	if _, _, err := installBundle(t.Context(), spec, say); err == nil {
		t.Fatal("an install without its marker was reused")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("the unfinished install was kept", err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{BundleDisk, BundleAux, BundleModel, BundleIdentity, installedMarker} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, reused, err := installBundle(t.Context(), spec, say)
	if err != nil || !reused || got != dir {
		t.Fatal(got, reused, err)
	}
}

func TestHostTimeZone(t *testing.T) {
	for _, tc := range []struct{ tz, want string }{
		{"Asia/Singapore", "Asia/Singapore"},
		{":America/Los_Angeles", "America/Los_Angeles"},
		{"Etc/GMT+8", "Etc/GMT+8"},
		{"UTC", "UTC"},
		{"../../etc/passwd", ""},
		{"Asia/Singapore; reboot", ""},
	} {
		saved := time.Local
		time.Local = time.FixedZone(tc.tz, 0)
		got := hostTimeZone()
		time.Local = saved
		if got != tc.want {
			t.Errorf("TZ %q: got %q, want %q", tc.tz, got, tc.want)
		}
	}
	if zone := hostTimeZone(); zone != "" && !zoneName.MatchString(zone) {
		t.Fatal(zone)
	}
}
