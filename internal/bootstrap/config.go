// Package bootstrap discovers local runtime prerequisites without contacting clivmd.
package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"clivm/internal/protocol"
)

type HostConfig struct {
	OpenHarmonyDir string `json:"openharmony_dir,omitempty"`
	HDCPath        string `json:"hdc_path,omitempty"`
	// DevEcoDevice names a device of DevEco Studio's emulator. DevEcoDir has
	// it if it is not in DevEco's default place.
	DevEcoDevice     string `json:"deveco_device,omitempty"`
	DevEcoDir        string `json:"deveco_dir,omitempty"`
	AndroidAVD       string `json:"android_avd,omitempty"`
	AndroidFastUIJar string `json:"android_fastui_jar,omitempty"`
	IOSTemplateUDID  string `json:"ios_template_udid,omitempty"`
	// VPhoneBin is the vphone-cli that runs virtual iPhones. VPhoneDir has
	// the phones, and VPhoneTemplate names what sessions are copies of.
	VPhoneBin       string `json:"vphone_bin,omitempty"`
	VPhoneDir       string `json:"vphone_dir,omitempty"`
	VPhoneTemplate  string `json:"vphone_template,omitempty"`
	WindowsTemplate string `json:"windows_template_dir,omitempty"`
	WindowsFirmware string `json:"windows_firmware,omitempty"`
	MacOSTemplate   string `json:"macos_template_dir,omitempty"`
	// The snapshots of a freshly booted guest that clivm up starts from.
	OpenHarmonyFastStart string `json:"openharmony_fast_start,omitempty"`
	WindowsFastStart     string `json:"windows_fast_start,omitempty"`
	AndroidFastStart     string `json:"android_fast_start,omitempty"`
	IOSFastStart         string `json:"ios_fast_start,omitempty"` // of a virtual iPhone
	// InteractiveDaemon has launchd start clivmd on macOS, free of the
	// scheduling limit of the terminal it is started from.
	InteractiveDaemon bool `json:"interactive_daemon,omitempty"`
}

// FastStart returns the field that names the target's fast start snapshot, or
// nil for a target without fast start.
func (cfg *HostConfig) FastStart(target protocol.TargetOS) *string {
	switch target {
	case protocol.TargetHarmonyOS:
		return &cfg.OpenHarmonyFastStart
	case protocol.TargetWindows:
		return &cfg.WindowsFastStart
	case protocol.TargetAndroid:
		return &cfg.AndroidFastStart
	case protocol.TargetIOS:
		return &cfg.IOSFastStart
	}
	return nil
}

func configPath() (string, error) {
	if file := strings.TrimSpace(os.Getenv("CLIVM_HOST_CONFIG")); file != "" {
		return file, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".clivm", "host.json"), nil
}

func LoadHostConfig() (HostConfig, error) {
	var cfg HostConfig
	file, err := configPath()
	if err != nil {
		return cfg, err
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return HostConfig{}, fmt.Errorf("parse %s: %w", file, err)
	}
	return cfg, nil
}

func SaveHostConfig(cfg HostConfig) error {
	file, err := configPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".host-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	err = enc.Encode(cfg)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

func first(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// Effective resolves runtime overrides without persisting unrelated environment variables.
func (cfg HostConfig) Effective() HostConfig {
	cfg.OpenHarmonyDir = first(os.Getenv("CLIVM_OPENHARMONY_DIR"), cfg.OpenHarmonyDir)
	if home, err := os.UserHomeDir(); err == nil && cfg.OpenHarmonyDir == "" {
		cfg.OpenHarmonyDir = filepath.Join(home, ".clivm", "openharmony")
	}
	cfg.HDCPath = first(os.Getenv("CLIVM_HDC_PATH"), cfg.HDCPath)
	if name := first(os.Getenv("CLIVM_HARMONY_EMULATOR")); name != "" && name != cfg.DevEcoDevice {
		cfg.DevEcoDevice, cfg.DevEcoDir = name, ""
	}
	cfg.AndroidAVD = first(os.Getenv("CLIVM_ANDROID_AVD"), cfg.AndroidAVD)
	cfg.AndroidFastUIJar = first(os.Getenv("CLIVM_ANDROID_FASTUI_JAR"), cfg.AndroidFastUIJar)
	cfg.IOSTemplateUDID = first(os.Getenv("CLIVM_IOS_TEMPLATE_UDID"), cfg.IOSTemplateUDID)
	cfg.VPhoneDir = first(os.Getenv("CLIVM_VPHONE_DIR"), cfg.VPhoneDir)
	if home, err := os.UserHomeDir(); err == nil && cfg.VPhoneDir == "" {
		cfg.VPhoneDir = filepath.Join(home, ".clivm", "vphone")
	}
	cfg.VPhoneBin = first(os.Getenv("CLIVM_VPHONE_BIN"), cfg.VPhoneBin, installedVPhone(cfg.VPhoneDir))
	cfg.VPhoneTemplate = first(os.Getenv("CLIVM_VPHONE_TEMPLATE"), cfg.VPhoneTemplate)
	cfg.WindowsTemplate = first(os.Getenv("CLIVM_QEMU_TEMPLATE_DIR"), os.Getenv("CLIVM_WINDOWS_TEMPLATE_DIR"), cfg.WindowsTemplate)
	cfg.WindowsFirmware = first(os.Getenv("CLIVM_QEMU_FIRMWARE"), os.Getenv("CLIVM_WIN_FIRMWARE"), cfg.WindowsFirmware)
	cfg.MacOSTemplate = first(os.Getenv("CLIVM_UNIXNU_TEMPLATE_DIR"), os.Getenv("CLIVM_MACOS_TEMPLATE_DIR"), cfg.MacOSTemplate)
	return cfg
}
