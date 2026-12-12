// Package inject prepares per-process launch options for isolated debug apps.
// It never changes the host environment or starts a device command.
package inject

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const DefaultBridgePort = 7734

type DarwinInjectConfig struct {
	DylibPath  string
	BridgePort int
	FixtureDir string
	// TargetBinary is the executable inside the debug app, not its bundle.
	TargetBinary string
	// Epoch scopes recorded network events. Zero selects the initial epoch (1).
	Epoch uint64
}

func port(n int) string {
	if n == 0 {
		n = DefaultBridgePort
	}
	if n < 1 || n > 65535 {
		return ""
	}
	return strconv.Itoa(n)
}

func regular(path string) (fs.FileInfo, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, ":\r\n\x00") {
		return nil, errors.New("expected a single absolute path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		return nil, errors.New("expected regular unprivileged Mach-O file")
	}
	return info, nil
}

const (
	lcIDDylib         = 0xd
	lcBuildVersion    = 0x32
	platformMacOS     = 1
	platformSimulator = 7
)

func platform(f *macho.File) uint32 {
	for _, load := range f.Loads {
		b := load.Raw()
		if len(b) >= 24 && f.ByteOrder.Uint32(b) == lcBuildVersion {
			return f.ByteOrder.Uint32(b[8:])
		}
	}
	return 0
}

// ValidateDylib checks the thin 64-bit Mach-O header and install-name command.
func ValidateDylib(path string) error {
	_, err := dylibPlatform(path)
	return err
}

func dylibPlatform(path string) (uint32, error) {
	if _, err := regular(path); err != nil {
		return 0, err
	}
	f, err := macho.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if f.Magic != macho.Magic64 || f.ByteOrder != binary.LittleEndian || f.Type != macho.TypeDylib || f.Cpu != macho.CpuArm64 {
		return 0, errors.New("expected arm64 MH_DYLIB")
	}
	for _, load := range f.Loads {
		b := load.Raw()
		if len(b) > 24 && f.ByteOrder.Uint32(b) == lcIDDylib {
			off := f.ByteOrder.Uint32(b[8:])
			if off >= 24 && uint64(off) < uint64(len(b)) && bytes.IndexByte(b[off:], 0) > 0 {
				return platform(f), nil
			}
		}
	}
	return 0, errors.New("missing Mach-O dylib install name")
}

func debugEntitlement(data []byte) bool {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var key string
	for {
		tok, err := decoder.Token()
		if err != nil {
			return false
		}
		if start, ok := tok.(xml.StartElement); ok {
			if start.Name.Local == "key" {
				if decoder.DecodeElement(&key, &start) != nil {
					return false
				}
			} else {
				if start.Name.Local == "true" && (key == "com.apple.security.get-task-allow" || key == "get-task-allow") {
					return true
				}
				key = ""
			}
		}
	}
}

func validateTarget(path string, want uint32) error {
	info, err := regular(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0111 == 0 {
		return errors.New("target lacks execute permission")
	}
	f, err := macho.Open(path)
	if err != nil {
		fat, e := macho.OpenFat(path)
		if e != nil {
			return err
		}
		defer fat.Close()
		for _, arch := range fat.Arches {
			if arch.Cpu == macho.CpuArm64 {
				f = arch.File
				break
			}
		}
	} else {
		defer f.Close()
	}
	if f == nil || f.Cpu != macho.CpuArm64 || f.Type != macho.TypeExec || f.Magic != macho.Magic64 || platform(f) != want {
		return errors.New("target must be an arm64 executable for the requested platform")
	}
	if runtime.GOOS != "darwin" {
		return errors.New("Darwin target verification requires macOS")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const codesign = "/usr/bin/codesign"
	if err = exec.CommandContext(ctx, codesign, "--verify", "--strict", path).Run(); err != nil {
		return fmt.Errorf("invalid target signature: %w", err)
	}
	display, err := exec.CommandContext(ctx, codesign, "-dv", "--verbose=4", path).CombinedOutput()
	if err != nil {
		return err
	}
	flags := regexp.MustCompile(`(?m)^CodeDirectory .*flags=0x([[:xdigit:]]+)`).FindSubmatch(display)
	if len(flags) != 2 {
		return errors.New("missing target signing flags")
	}
	bits, err := strconv.ParseUint(string(flags[1]), 16, 32)
	// Reject restricted, library-validation and hardened-runtime binaries.
	if err != nil || bits&(0x800|0x2000|0x10000) != 0 {
		return errors.New("target restricts dynamic loading")
	}
	if bits&2 != 0 && f.Symtab != nil {
		for _, sym := range f.Symtab.Syms {
			if sym.Type == 0x66 {
				return nil
			} // N_OSO in an ad hoc local debug build
		}
	}
	ent, err := exec.CommandContext(ctx, codesign, "--display", "--entitlements", "-", "--xml", path).Output()
	if err != nil || !debugEntitlement(ent) {
		return errors.New("target lacks debug entitlement or local debug symbols")
	}
	return nil
}

// Validate returns the reason Env or SimctlChildEnv would fail closed.
func (c DarwinInjectConfig) Validate(simulator bool) error {
	if port(c.BridgePort) == "" {
		return errors.New("invalid bridge port")
	}
	if c.FixtureDir != "" && (!filepath.IsAbs(c.FixtureDir) || strings.ContainsAny(c.FixtureDir, "\r\n\x00")) {
		return errors.New("invalid fixture directory")
	}
	p, err := dylibPlatform(c.DylibPath)
	if err != nil {
		return err
	}
	want := uint32(platformMacOS)
	if simulator {
		want = platformSimulator
	}
	if p != want {
		return errors.New("dylib platform mismatch")
	}
	return validateTarget(c.TargetBinary, want)
}

func (c DarwinInjectConfig) env(simulator bool) []string {
	if c.Validate(simulator) != nil {
		return nil
	}
	env := []string{"DYLD_INSERT_LIBRARIES=" + c.DylibPath, "CLIVM_APP_BRIDGE_PORT=" + port(c.BridgePort)}
	if c.FixtureDir != "" {
		env = append(env, "CLIVM_FIXTURE_DIR="+c.FixtureDir)
	}
	if c.Epoch != 0 {
		env = append(env, "CLIVM_APP_BRIDGE_EPOCH="+strconv.FormatUint(c.Epoch, 10))
	}
	return env
}
func (c DarwinInjectConfig) Env() []string { return c.env(false) }
func (c DarwinInjectConfig) SimctlChildEnv() map[string]string {
	env := c.env(true)
	if env == nil {
		return nil
	}
	m := make(map[string]string, len(env))
	for _, s := range env {
		k, v, _ := strings.Cut(s, "=")
		m["SIMCTL_CHILD_"+k] = v
	}
	return m
}

type AndroidInjectConfig struct {
	BridgePort int
	Package    string
}

var packageName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)

// AmStartExtras requires the debug app's startup hook to consume the extra.
func (c AndroidInjectConfig) AmStartExtras() []string {
	if !packageName.MatchString(c.Package) || port(c.BridgePort) == "" {
		return nil
	}
	return []string{"--es", "clivm_bridge_port", port(c.BridgePort)}
}

// BroadcastArgs targets only the specified debug package's opt-in receiver.
func (c AndroidInjectConfig) BroadcastArgs() []string {
	extras := c.AmStartExtras()
	if extras == nil {
		return nil
	}
	return append([]string{"am", "broadcast", "-a", "com.clivm.APP_BRIDGE_START", "-p", c.Package}, extras...)
}
