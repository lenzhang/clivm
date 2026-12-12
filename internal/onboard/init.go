package onboard

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	p "clivm/internal/protocol"
)

type InitReport struct {
	Scan       ProjectScan
	ConfigPath string
	IgnorePath string
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

func scalar(s string) string {
	if identifier.MatchString(s) {
		return s
	}
	data, _ := json.Marshal(s)
	return string(data)
}

// GenerateRecipeYAML keeps the first recipe active. The CLI accepts one
// EnvironmentRecipe and rejects unknown keys, including build_cmd.
func GenerateRecipeYAML(scan ProjectScan) ([]byte, error) {
	if len(scan.Recipes) == 0 {
		return nil, errors.New("no supported app detected in project")
	}
	var b strings.Builder
	b.WriteString("# Review app_id and artifact_path, build the guest app, then run clivm up.\n")
	for _, note := range scan.Notes {
		fmt.Fprintf(&b, "# %s\n", strings.ReplaceAll(note, "\n", "\n# "))
	}
	for i, r := range scan.Recipes {
		prefix := ""
		if i != 0 {
			b.WriteString("\n# Alternative profile. Copy the fields below into a separate recipe and uncomment them.\n")
			prefix = "# "
		}
		if r.Target == p.TargetHarmonyOS {
			b.WriteString("# HarmonyOS NEXT uses the harmonyos provider target.\n")
		}
		if r.BuildCmd != "" {
			fmt.Fprintf(&b, "# build_cmd: %s\n", strings.ReplaceAll(r.BuildCmd, "\n", "\n# "))
		}
		fmt.Fprintf(&b, "%sname: %s\n%starget: %s\n", prefix, scalar(r.Name), prefix, scalar(string(r.Target)))
		if r.AppID == "" {
			b.WriteString("# Replace the example ID with the installed app identifier.\n")
		}
		fmt.Fprintf(&b, "%sapp_id: %s\n", prefix, scalar(first(r.AppID, "com.example.app")))
		if r.ArtifactPath != "" {
			fmt.Fprintf(&b, "%sartifact_path: %s\n", prefix, scalar(r.ArtifactPath))
		} else {
			b.WriteString("# artifact_path: relative/path/to/built/app\n")
		}
	}
	return []byte(b.String()), nil
}

func WriteInitConfig(rootDir string, overwrite bool) (InitReport, error) {
	scan, err := ScanProject(rootDir)
	report := InitReport{Scan: scan, ConfigPath: filepath.Join(rootDir, "clivm.yaml"), IgnorePath: filepath.Join(rootDir, ".clivm", ".gitignore")}
	if err != nil {
		return report, err
	}
	data, err := GenerateRecipeYAML(scan)
	if err != nil {
		return report, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return report, err
	}
	defer root.Close()
	if !overwrite {
		if _, err := root.Lstat("clivm.yaml"); err == nil {
			return report, fmt.Errorf("clivm.yaml: %w", fs.ErrExist)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return report, err
		}
	}
	if err = root.MkdirAll(".clivm", 0755); err != nil {
		return report, err
	}
	if err = create(root, ".clivm/.gitignore", []byte("*\n!.gitignore\n")); err != nil && !errors.Is(err, fs.ErrExist) {
		return report, err
	}
	if overwrite {
		_, err = replace(root, "clivm.yaml", data)
	} else {
		err = create(root, "clivm.yaml", data)
	}
	return report, err
}

func create(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		root.Remove(name)
	}
	return err
}

// Replace changed files atomically, keeping unchanged files' timestamps.
func replace(root *os.Root, name string, data []byte) (bool, error) {
	if info, err := root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("%s is not a regular file", name)
		}
		old, err := root.ReadFile(name)
		if err != nil {
			return false, err
		}
		if bytes.Equal(old, data) {
			return false, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	tmp := name + "." + rand.Text()
	if err := create(root, tmp, data); err != nil {
		return false, err
	}
	if err := root.Rename(tmp, name); err != nil {
		root.Remove(tmp)
		return false, err
	}
	return true, nil
}
