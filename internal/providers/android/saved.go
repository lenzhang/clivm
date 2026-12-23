package android

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	device "clivm/internal/adapters/android"
)

// iniValue reads one key of an emulator .ini file, which has "key = value"
// or "key=value" lines. It returns "" if the file or the key is missing.
func iniValue(file, key string) string {
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// savedGPU returns the -gpu mode the AVD snapshot in dir was saved with, or ""
// if it is not known.
func savedGPU(dir string) string {
	mode := iniValue(filepath.Join(dir, "hardware.ini"), "hw.gpu.mode")
	if !slices.Contains(GPUModes, mode) {
		return ""
	}
	return mode
}

// loadsSnapshots returns an error for an AVD whose settings have the emulator
// ignore every snapshot. It says so only in its log, and boots.
func loadsSnapshots(avd string) error {
	config := filepath.Join(avd, "config.ini")
	if v := strings.ToLower(iniValue(config, "fastboot.forceColdBoot")); v != "yes" && v != "true" && v != "1" {
		return nil
	}
	return fmt.Errorf("the AVD is set to Cold Boot, so the emulator ignores snapshots: choose Quick Boot for it in Android Studio, or set fastboot.forceColdBoot=no in %s", config)
}

// avdStamp changes when the AVD gets other settings or another system image.
// It returns "" if the AVD has no readable settings.
func avdStamp(avd string) string {
	config, err := os.ReadFile(filepath.Join(avd, "config.ini"))
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write(config)
	image := iniValue(filepath.Join(avd, "config.ini"), "image.sysdir.1")
	if !filepath.IsAbs(image) {
		_, root, _ := device.LookupSDKToolRoot("emulator", "emulator")
		image = filepath.Join(root, image)
	}
	if st, err := os.Stat(filepath.Join(image, "system.img")); err == nil {
		fmt.Fprintf(h, "\x00%d\x00%d", st.Size(), st.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

func readSaved(dir string) (*androidSnapshot, error) {
	b, err := os.ReadFile(filepath.Join(dir, "android_snapshot.json"))
	if err != nil {
		return nil, err
	}
	var meta androidSnapshot
	if err = json.Unmarshal(b, &meta); err != nil {
		return nil, err
	}
	if !avdName.MatchString(meta.SnapshotTag) || !avdName.MatchString(meta.AVDName) {
		return nil, errors.New("invalid snapshot tag or AVD name")
	}
	return &meta, nil
}

// SnapshotFits reports whether the AVD can still stand in for the one that the
// snapshot in dir was saved from.
func SnapshotFits(dir, avd string) error {
	meta, err := readSaved(dir)
	if err != nil {
		return err
	}
	if meta.AVDName != avd {
		return fmt.Errorf("it is for the AVD %s", meta.AVDName)
	}
	home, _ := os.UserHomeDir()
	path := ResolveAVDPath(home, avd)
	if path == "" {
		return fmt.Errorf("cannot find the AVD %s", avd)
	}
	if err := loadsSnapshots(path); err != nil {
		return err
	}
	if meta.AVDStamp == "" || meta.AVDStamp != avdStamp(path) {
		return errors.New("the AVD or its system image has changed since")
	}
	return nil
}

// SnapshotFits implements providers.SnapshotFitter.
func (r *Provider) SnapshotFits(dir string) error { return SnapshotFits(dir, r.name) }

// markUsed notes in a copy of a stored snapshot when a start last used it.
func markUsed(dir string) {
	now := time.Now()
	os.Chtimes(filepath.Join(dir, snapshotIDFile), now, now)
}

// dropCopies removes copies of stored snapshots from the AVD that no start has
// used for an hour. Each is as large as the guest's memory, and the next start
// from that snapshot makes a new one. An emulator that runs from one has its
// files open and keeps them.
func dropCopies(snapshots string) {
	markers, _ := filepath.Glob(filepath.Join(snapshots, "clivm_*", snapshotIDFile))
	for _, marker := range markers {
		if st, err := os.Lstat(marker); err == nil && time.Since(st.ModTime()) > time.Hour {
			os.RemoveAll(filepath.Dir(marker))
		}
	}
}
