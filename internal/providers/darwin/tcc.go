package darwin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// GrantTCC allows client, an executable path in the guest, the given
// services. It edits the system TCC database and user's in the Data volume
// of a powered-off macOS disk image. The running guest's SIP never sees the
// edit, and it needs no root on the host.
func GrantTCC(ctx context.Context, disk, user, client string, services []string) error {
	device, err := attachImage(ctx, disk)
	if err != nil {
		return err
	}
	defer exec.Command("/usr/bin/hdiutil", "detach", "-force", device).Run()
	volume, err := dataVolume(ctx, device)
	if err != nil {
		return err
	}
	mount, err := mountVolume(ctx, volume)
	if err != nil {
		return err
	}
	defer exec.Command("/usr/sbin/diskutil", "unmount", "force", volume).Run()
	system := filepath.Join(mount, "Library/Application Support/com.apple.TCC/TCC.db")
	if _, err := os.Stat(system); err != nil {
		return fmt.Errorf("the guest has no system TCC database yet: %w", err)
	}
	if err := grant(ctx, system, client, services); err != nil {
		return fmt.Errorf("system TCC database: %w", err)
	}
	if user != "" {
		db := filepath.Join(mount, "Users", user, "Library/Application Support/com.apple.TCC/TCC.db")
		if _, err := os.Stat(db); err == nil {
			if err := grant(ctx, db, client, services); err != nil {
				return fmt.Errorf("user TCC database: %w", err)
			}
		}
	}
	return nil
}

func plistJSON(ctx context.Context, out []byte, v any) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", "-")
	cmd.Stdin = bytes.NewReader(out)
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("plutil: %w", err)
	}
	return json.Unmarshal(data, v)
}

// attachImage attaches a raw disk image without mounting it and returns
// its whole-disk device.
func attachImage(ctx context.Context, disk string) (string, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", "attach", "-nomount", "-noverify", "-noautofsck",
		"-imagekey", "diskimage-class=CRawDiskImage", "-plist", disk).Output()
	if err != nil {
		return "", fmt.Errorf("hdiutil attach %s: %w", disk, err)
	}
	var attached struct {
		Entities []struct {
			Dev string `json:"dev-entry"`
		} `json:"system-entities"`
	}
	if err := plistJSON(ctx, out, &attached); err != nil {
		return "", err
	}
	whole := ""
	for _, e := range attached.Entities {
		name := strings.TrimPrefix(e.Dev, "/dev/")
		if strings.HasPrefix(name, "disk") && !strings.Contains(name[4:], "s") && (whole == "" || len(e.Dev) < len(whole)) {
			whole = e.Dev
		}
	}
	if whole == "" {
		return "", errors.New("hdiutil attached no disk")
	}
	return whole, nil
}

// dataVolume returns the APFS volume with the Data role on device.
func dataVolume(ctx context.Context, device string) (string, error) {
	base := strings.TrimPrefix(device, "/dev/")
	// APFS synthesizes the container shortly after attach.
	for attempt := 0; attempt < 20; attempt++ {
		out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "apfs", "list", "-plist").Output()
		if err != nil {
			return "", fmt.Errorf("diskutil apfs list: %w", err)
		}
		var list struct {
			Containers []struct {
				Stores []struct {
					ID string `json:"DeviceIdentifier"`
				} `json:"PhysicalStores"`
				Volumes []struct {
					ID    string   `json:"DeviceIdentifier"`
					Roles []string `json:"Roles"`
				} `json:"Volumes"`
			} `json:"Containers"`
		}
		if err := plistJSON(ctx, out, &list); err != nil {
			return "", err
		}
		for _, c := range list.Containers {
			if !slices.ContainsFunc(c.Stores, func(s struct {
				ID string `json:"DeviceIdentifier"`
			}) bool {
				return strings.HasPrefix(s.ID, base+"s")
			}) {
				continue
			}
			for _, v := range c.Volumes {
				if slices.Contains(v.Roles, "Data") {
					return v.ID, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("no APFS Data volume on %s", device)
}

func mountVolume(ctx context.Context, volume string) (string, error) {
	// nobrowse keeps the guest volume out of Finder and Spotlight.
	if out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "mount", "nobrowse", volume).CombinedOutput(); err != nil {
		return "", fmt.Errorf("diskutil mount %s: %w: %s", volume, err, strings.TrimSpace(string(out)))
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", "-plist", volume).Output()
	if err != nil {
		return "", err
	}
	var info struct {
		MountPoint string `json:"MountPoint"`
	}
	if err := plistJSON(ctx, out, &info); err != nil {
		return "", err
	}
	if info.MountPoint == "" {
		return "", fmt.Errorf("%s did not mount", volume)
	}
	return info.MountPoint, nil
}

// grant writes one allowed row per service for a path client. A NULL code
// requirement lets a rebuilt helper at the same path keep the grant.
func grant(ctx context.Context, db, client string, services []string) error {
	out, err := exec.CommandContext(ctx, "/usr/bin/sqlite3", db, "PRAGMA table_info(access);").Output()
	if err != nil {
		return fmt.Errorf("sqlite3 %s: %w", db, err)
	}
	columns := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if fields := strings.Split(line, "|"); len(fields) > 1 {
			columns[fields[1]] = true
		}
	}
	now := fmt.Sprint(time.Now().Unix())
	values := map[string]string{
		"client": quote(client), "client_type": "1", "auth_value": "2", "auth_reason": "4", "auth_version": "1",
		"csreq": "NULL", "policy_id": "NULL", "indirect_object_identifier_type": "0",
		"indirect_object_identifier": "'UNUSED'", "indirect_object_code_identity": "NULL", "flags": "0",
		"last_modified": now, "pid": "NULL", "pid_version": "NULL", "boot_uuid": "'UNUSED'", "last_reminded": now,
	}
	var names []string
	for name := range values {
		if columns[name] {
			names = append(names, name)
		}
	}
	if !columns["service"] || !columns["client"] || !columns["auth_value"] {
		return fmt.Errorf("unexpected TCC schema in %s", db)
	}
	slices.Sort(names)
	var sql strings.Builder
	sql.WriteString("BEGIN;")
	for _, service := range services {
		row := []string{quote(service)}
		for _, name := range names {
			row = append(row, values[name])
		}
		fmt.Fprintf(&sql, "DELETE FROM access WHERE service=%s AND client=%s;", quote(service), quote(client))
		fmt.Fprintf(&sql, "INSERT INTO access (service,%s) VALUES (%s);", strings.Join(names, ","), strings.Join(row, ","))
	}
	sql.WriteString("COMMIT;")
	if out, err := exec.CommandContext(ctx, "/usr/bin/sqlite3", db, sql.String()).CombinedOutput(); err != nil {
		return fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
