package onboard

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type InstallOptions struct {
	Targets    []string // claude, codex, agy, zcode, cursor, or all
	HomeDir    string   // defaults to os.UserHomeDir()
	ProjectDir string   // when set, prefer project installs where supported
	Version    string   // optional CLI release, in addition to bundle digest
}

type InstallTargetResult struct {
	Target  string
	Path    string // skill directory or Cursor rule
	Changed bool
	Err     error
}

type skillFile struct {
	name string
	data []byte
}

// manifestName records which bundle an agent has.
const manifestName = ".clivm-skill-version"

func readBundle(src fs.FS, version string) ([]skillFile, error) {
	if _, err := fs.Stat(src, "SKILL.md"); errors.Is(err, fs.ErrNotExist) {
		src, err = fs.Sub(src, "clivm")
		if err != nil {
			return nil, err
		}
	}
	refs, err := fs.Glob(src, "references/*.md")
	if err != nil {
		return nil, err
	}
	var files []skillFile
	hash := sha256.New()
	for _, name := range append([]string{"SKILL.md"}, refs...) {
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
			return nil, fs.ErrInvalid
		}
		data, err := fs.ReadFile(src, name)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return nil, fmt.Errorf("empty skill file %s", name)
		}
		fmt.Fprintf(hash, "%s %x\n", name, sha256.Sum256(data))
		files = append(files, skillFile{name, data})
	}
	manifest := fmt.Sprintf("sha256 %x\n", hash.Sum(nil))
	if version != "" {
		manifest = fmt.Sprintf("version %q\n", version) + manifest
	}
	return append(files, skillFile{manifestName, []byte(manifest)}), nil
}

type location struct{ target, home, project string }

var locations = []location{
	{"claude", ".claude/skills/clivm", ".claude/skills/clivm"},
	{"codex", ".codex/skills/clivm", ".agents/skills/clivm"},
	{"agy", ".gemini/config/skills/clivm", ".agent/skills/clivm"},
	{"zcode", ".zcode/skills/clivm", ""},
	{"cursor", ".cursor/skills/clivm", ".cursor/rules/clivm.mdc"},
}

// InstallSkills accepts skills.FS or its clivm subtree. Validate the whole
// selection before writing, then report each target even if one fails.
func InstallSkills(src fs.FS, opts InstallOptions) ([]InstallTargetResult, error) {
	if len(opts.Targets) == 0 {
		return nil, errors.New("select a skill target or all")
	}
	for _, name := range opts.Targets {
		if name != "all" && !slices.ContainsFunc(locations, func(l location) bool { return l.target == name }) {
			return nil, fmt.Errorf("unknown skill target %q", name)
		}
	}
	files, err := readBundle(src, opts.Version)
	if err != nil {
		return nil, err
	}
	var results []InstallTargetResult
	var failures []error
	for _, loc := range locations {
		if !slices.Contains(opts.Targets, "all") && !slices.Contains(opts.Targets, loc.target) {
			continue
		}
		base, dest := opts.HomeDir, loc.home
		if opts.ProjectDir != "" && loc.project != "" {
			base, dest = opts.ProjectDir, loc.project
		}
		if base == "" {
			base, err = os.UserHomeDir()
			if err != nil {
				return results, errors.Join(append(failures, err)...)
			}
		}
		changed, err := install(base, dest, files)
		results = append(results, InstallTargetResult{loc.target, filepath.Join(base, filepath.FromSlash(dest)), changed, err})
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", loc.target, err))
		}
	}
	return results, errors.Join(failures...)
}

// OutdatedSkills lists the agents whose skill below home differs from src.
func OutdatedSkills(src fs.FS, home string) ([]string, error) {
	files, err := readBundle(src, "")
	if err != nil {
		return nil, err
	}
	digest := files[len(files)-1].data
	var names []string
	for _, loc := range locations {
		dir := filepath.Join(home, filepath.FromSlash(loc.home))
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			continue
		}
		// The manifest may start with the version of the clivm that wrote it.
		b, err := os.ReadFile(filepath.Join(dir, manifestName))
		if err != nil || !bytes.HasSuffix(b, digest) {
			names = append(names, loc.target)
		}
	}
	return names, nil
}

func install(base, dest string, files []skillFile) (bool, error) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return false, err
	}
	defer root.Close()
	changed := false
	for _, file := range files {
		name := path.Join(dest, file.name)
		data := file.data
		if path.Ext(dest) == ".mdc" {
			name = path.Join(path.Dir(dest), "clivm", file.name)
			if file.name == "SKILL.md" {
				name = dest
				// Keep the references next to the rule in their own namespace.
				_, body, ok := bytes.Cut(data, []byte("\n---\n"))
				if !ok {
					body = data
				}
				data = append([]byte("---\ndescription: Verify apps with headless CLIVM guests\nalwaysApply: false\n---\n"),
					bytes.ReplaceAll(body, []byte("](references/"), []byte("](clivm/references/"))...)
			}
		}
		if err := root.MkdirAll(path.Dir(name), 0755); err != nil {
			return changed, err
		}
		wrote, err := replace(root, name, data)
		if err != nil {
			return changed, err
		}
		changed = changed || wrote
	}
	return changed, nil
}

// SkillTargets lists the destinations supported by InstallSkills.
func SkillTargets(project bool) []string {
	var names []string
	for _, loc := range locations {
		if !project || loc.project != "" {
			names = append(names, loc.target)
		}
	}
	return names
}
