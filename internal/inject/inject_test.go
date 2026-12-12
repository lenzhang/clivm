package inject

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestRejectInvalidDylib(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lib.dylib")
	c := DarwinInjectConfig{DylibPath: path}
	for _, b := range [][]byte{nil, []byte("not a library"), {0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0, 0, 0, 0, 0, 6}} {
		if b != nil {
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if ValidateDylib(path) == nil || c.Env() != nil || c.SimctlChildEnv() != nil {
			t.Fatal("accepted missing or malformed library")
		}
	}
}

func TestDarwinLaunch(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Apple toolchain")
	}
	for _, sim := range []bool{false, true} {
		dir := t.TempDir()
		sdk, target := "macosx", "arm64-apple-macosx13.0"
		if sim {
			sdk, target = "iphonesimulator", "arm64-apple-ios16.0-simulator"
		}
		sdkPath, err := exec.Command("xcrun", "--sdk", sdk, "--show-sdk-path").Output()
		if err != nil {
			t.Skipf("no %s SDK", sdk)
		}
		compile := func(name string, flags ...string) string {
			t.Helper()
			out := filepath.Join(dir, name)
			args := []string{"--sdk", sdk, "clang", "-target", target, "-isysroot", strings.TrimSpace(string(sdkPath)), "-x", "c", "-", "-o", out}
			cmd := exec.Command("xcrun", append(args, flags...)...)
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader("int main(void){return 0;}\n")
			if b, e := cmd.CombinedOutput(); e != nil {
				t.Fatalf("%s: %v", b, e)
			}
			return out
		}
		lib := compile("test.dylib", "-dynamiclib")
		bin := compile("Debug", "-g")
		if err := ValidateDylib(lib); err != nil {
			t.Fatal(err)
		}
		if ValidateDylib(bin) == nil {
			t.Fatal("accepted executable as dylib")
		}
		c := DarwinInjectConfig{DylibPath: lib, TargetBinary: bin, BridgePort: 7744, FixtureDir: dir, Epoch: 3}
		if err := c.Validate(sim); err != nil {
			t.Fatal(err)
		}
		if c.Validate(!sim) == nil {
			t.Fatal("wrong platform")
		}
		if sim {
			env := c.SimctlChildEnv()
			if env["SIMCTL_CHILD_DYLD_INSERT_LIBRARIES"] != lib || env["SIMCTL_CHILD_CLIVM_APP_BRIDGE_PORT"] != "7744" || env["SIMCTL_CHILD_CLIVM_APP_BRIDGE_EPOCH"] != "3" || env["SIMCTL_CHILD_CLIVM_FIXTURE_DIR"] != dir {
				t.Fatal(env)
			}
		} else {
			c.BridgePort = 0
			env := c.Env()
			if !slices.Contains(env, "DYLD_INSERT_LIBRARIES="+lib) || !slices.Contains(env, "CLIVM_APP_BRIDGE_PORT=7734") {
				t.Fatal(env)
			}
		}
		c.TargetBinary = compile("Release")
		if c.Validate(sim) == nil {
			t.Fatal("accepted release build")
		}
		c.TargetBinary = ""
		if c.Validate(sim) == nil {
			t.Fatal("accepted missing target")
		}
		c.TargetBinary = bin
		c.BridgePort = 65536
		if c.Validate(sim) == nil {
			t.Fatal("accepted invalid port")
		}
	}
}

func TestAndroid(t *testing.T) {
	c := AndroidInjectConfig{Package: "org.example.demo"}
	if !slices.Equal(c.AmStartExtras(), []string{"--es", "clivm_bridge_port", "7734"}) {
		t.Fatal(c.AmStartExtras())
	}
	if !slices.Equal(c.BroadcastArgs(), []string{"am", "broadcast", "-a", "com.clivm.APP_BRIDGE_START", "-p", c.Package, "--es", "clivm_bridge_port", "7734"}) {
		t.Fatal(c.BroadcastArgs())
	}
	c.Package = "invalid -p other"
	if c.BroadcastArgs() != nil || c.AmStartExtras() != nil {
		t.Fatal("accepted invalid package")
	}
}
