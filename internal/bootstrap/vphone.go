package bootstrap

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"clivm/internal/providers/vphone"
)

const vphoneTool = "VPhone.bundle/Contents/MacOS/vphone-cli"

func installedVPhone(dir string) string {
	if !vphone.Supported() {
		return ""
	}
	return first(file(filepath.Join(dir, vphoneTool), filepath.Join("/Applications", vphoneTool)), executable("vphone-cli"))
}

// VPhoneBinary finds vphone-cli in what the user names: the program, its
// VPhone.bundle, or the folder of that.
func VPhoneBinary(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return path, nil
	}
	if bin := file(filepath.Join(path, "Contents", "MacOS", "vphone-cli"), filepath.Join(path, vphoneTool)); bin != "" {
		return bin, nil
	}
	return "", &os.PathError{Op: "find vphone-cli in", Path: path, Err: os.ErrNotExist}
}

// VPhoneConfig is what cfg and the environment say about virtual iPhones.
func VPhoneConfig(cfg HostConfig) vphone.Config {
	number := func(key string, low, high int) int {
		v := strings.TrimSpace(os.Getenv(key))
		n, err := strconv.Atoi(v)
		if v != "" && (err != nil || n < low || n > high) {
			log.Printf("Ignoring %s=%q: expected a whole number from %d to %d", key, v, low, high)
			return 0
		}
		return n
	}
	return vphone.Config{
		Binary: cfg.VPhoneBin, Dir: cfg.VPhoneDir, Template: cfg.VPhoneTemplate,
		CPUs: number("CLIVM_VPHONE_CPUS", 2, 16), MemoryMiB: number("CLIVM_VPHONE_MEMORY_MIB", 3072, 32768), Max: number("CLIVM_VPHONE_MAX", 1, 64),
		BootTimeout: time.Duration(number("CLIVM_VPHONE_BOOT_TIMEOUT", 10, 3600)) * time.Second,
	}
}
