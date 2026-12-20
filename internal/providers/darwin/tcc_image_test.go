package darwin

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestGrantTCCDiskImage runs GrantTCC on a raw APFS disk image laid out like
// a macOS guest's. It attaches and mounts the image (hidden from Finder), so
// it runs only with CLIVM_TEST_DISKIMAGE=1.
func TestGrantTCCDiskImage(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getenv("CLIVM_TEST_DISKIMAGE") != "1" {
		t.Skip("set CLIVM_TEST_DISKIMAGE=1 on macOS to attach a test disk image")
	}
	disk := os.Getenv("CLIVM_TEST_TCC_DISK")
	if disk == "" {
		t.Skip("set CLIVM_TEST_TCC_DISK to a raw image with an APFS Data volume holding TCC databases")
	}
	work := filepath.Join(t.TempDir(), "Disk.img")
	if out, err := exec.Command("/bin/cp", "-c", disk, work).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	ctx := t.Context()
	for range 2 {
		if err := GrantTCC(ctx, work, "clivm", HelperPath, TCCServices); err != nil {
			t.Fatal(err)
		}
	}
	device, err := attachImage(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Command("/usr/bin/hdiutil", "detach", "-force", device).Run()
	volume, err := dataVolume(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	mount, err := mountVolume(ctx, volume)
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Command("/usr/sbin/diskutil", "unmount", "force", volume).Run()
	for _, db := range []string{"Library/Application Support/com.apple.TCC/TCC.db", "Users/clivm/Library/Application Support/com.apple.TCC/TCC.db"} {
		out, err := exec.Command("/usr/bin/sqlite3", filepath.Join(mount, db), "SELECT count(*) FROM access WHERE client='"+HelperPath+"' AND auth_value=2;").Output()
		if err != nil || strings.TrimSpace(string(out)) != "6" {
			t.Fatalf("%s: %q %v", db, out, err)
		}
	}
}
