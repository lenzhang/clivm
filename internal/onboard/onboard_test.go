package onboard_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"clivm/internal/client"
	"clivm/internal/onboard"
	"clivm/skills"
)

func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		file := filepath.Join(root, name)
		dir := filepath.Dir(file)
		if strings.HasSuffix(name, "/") {
			dir = file
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if file != dir {
			if err := os.WriteFile(file, []byte(body), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestProjectRecipes(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		files                      map[string]string
		targets, id, cmd, artifact string
	}{
		{"Android", map[string]string{
			"app/build.gradle.kts":             "// applicationId = \"old\"\nnamespace = \"app.ns\"\napplicationId = \"org.example.demo\"",
			"app/src/main/AndroidManifest.xml": `<manifest package="app.fallback"/>`,
		}, "android", "org.example.demo", "./gradlew assembleDebug", "app/build/outputs/apk/debug/app-debug.apk"},
		{"Gradle", map[string]string{"app/build.gradle": "namespace 'org.example.demo'"}, "android", "org.example.demo", "./gradlew assembleDebug", ""},
		{"Manifest", map[string]string{"app/src/main/AndroidManifest.xml": `<manifest package="org.example.old"/>`}, "android", "org.example.old", "", ""},
		{"Xcode", map[string]string{"App.xcodeproj/": "", "App/Info.plist": "<key>CFBundleIdentifier</key>\n<string>org.example.ios</string>"}, "ios", "org.example.ios", "xcodebuild", ""},
		{"Workspace", map[string]string{"ios/App.xcworkspace/": ""}, "ios", "", "xcodebuild", ""},
		{"macOS", map[string]string{"macos/App.xcodeproj/project.pbxproj": "PRODUCT_BUNDLE_IDENTIFIER = org.example.mac;"}, "macos", "org.example.mac", "xcodebuild", ""},
		{"macOS SDK", map[string]string{"App.xcodeproj/project.pbxproj": "SDKROOT = macosx; PRODUCT_BUNDLE_IDENTIFIER = org.example.mac;"}, "macos", "org.example.mac", "xcodebuild", ""},
		{"Swift", map[string]string{"Package.swift": "platforms: [.macOS(.v12), .iOS(.v15)]"}, "ios,macos", "", "", ""},
		{"HarmonyOS NEXT", map[string]string{"oh-package.json5": "{}", "AppScope/app.json5": "{ app: { /* demo */ bundleName: 'org.example.hap', }, }"}, "harmonyos", "org.example.hap", "hvigorw assembleHap", "entry/build/default/outputs/default/entry-default-signed.hap"},
		{"Flutter", map[string]string{"pubspec.yaml": "name: app", "android/app/build.gradle": `applicationId "org.example.app"`, "ios/": "", "macos/": ""}, "android,ios,macos", "org.example.app", "flutter build apk", "build/app/outputs/flutter-apk/app-debug.apk"},
		{"Tauri", map[string]string{"src-tauri/tauri.conf.json": `{"identifier":"org.example.tauri"}`}, "macos,windows", "org.example.tauri", "cargo tauri build", ""},
		{"React Native", map[string]string{"package.json": `{"dependencies":{"react-native":"*"}}`}, "android,ios", "", "", ""},
		{"Expo", map[string]string{"package.json": `{"dependencies":{"expo":"*"}}`}, "android,ios", "", "", ""},
		{"Electron", map[string]string{"package.json": `{"devDependencies":{"electron":"*"},"build":{"appId":"org.example.desktop"}}`}, "macos,windows", "org.example.desktop", "npm run build", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fixture(t, tc.files)
			scan, err := onboard.ScanProject(root)
			if err != nil {
				t.Fatal(err)
			}
			var targets []string
			for _, r := range scan.Recipes {
				targets = append(targets, string(r.Target))
			}
			if strings.Join(targets, ",") != tc.targets {
				t.Fatalf("%+v", scan)
			}
			r := scan.Recipes[0]
			if r.AppID != tc.id || !strings.HasPrefix(r.BuildCmd, tc.cmd) || tc.artifact != "" && r.ArtifactPath != tc.artifact {
				t.Fatalf("%+v", r)
			}
			data, err := onboard.GenerateRecipeYAML(scan)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "Flutter" && !bytes.Contains(data, []byte("Flutter semantics")) {
				t.Fatal("missing hybrid guidance")
			}
			if strings.Contains(string(data), root) {
				t.Fatal("absolute project path in recipe")
			}
			report, err := onboard.WriteInitConfig(root, false)
			if err != nil || !reflect.DeepEqual(report.Scan, scan) {
				t.Fatal(err)
			}
			if read(t, report.ConfigPath) != string(data) || read(t, report.IgnorePath) == "" {
				t.Fatal("written recipe or ignore file")
			}
			parsed, err := client.ParseRecipe(data)
			if err != nil || parsed.Target != r.Target || parsed.AppID == "" || parsed.ArtifactPath != r.ArtifactPath {
				t.Fatalf("%s %v", data, err)
			}
			for _, target := range targets[1:] {
				if !strings.Contains(string(data), "# target: "+target) {
					t.Fatal("missing alternate", target)
				}
			}
		})
	}
}

func TestScanBoundsAndOverwrite(t *testing.T) {
	files := map[string]string{"a/b/c/d/Package.swift": "", "package.json": `{"name":"react-native"}`}
	for _, ignore := range []string{".git", "node_modules", "build", ".build", "DerivedData", "vendor"} {
		files[ignore+"/AndroidManifest.xml"] = ""
	}
	root := fixture(t, files)
	if scan, err := onboard.ScanProject(root); err != nil || len(scan.Recipes) != 0 {
		t.Fatal(scan, err)
	}
	if _, err := onboard.WriteInitConfig(root, false); err == nil {
		t.Fatal("unknown project")
	}
	root = fixture(t, map[string]string{"App.xcodeproj/": "", "clivm.yaml": "custom", ".clivm/.gitignore": "keep"})
	report, err := onboard.WriteInitConfig(root, false)
	if !errors.Is(err, fs.ErrExist) || read(t, report.ConfigPath) != "custom" {
		t.Fatal("overwrite without opt-in", err)
	}
	report, err = onboard.WriteInitConfig(root, true)
	if err != nil || read(t, report.ConfigPath) == "custom" || read(t, report.IgnorePath) != "keep" {
		t.Fatal("overwrite", err)
	}
}

func TestOutdatedSkills(t *testing.T) {
	home := t.TempDir()
	check := func(want ...string) {
		t.Helper()
		if got, err := onboard.OutdatedSkills(skills.FS, home); err != nil || !slices.Equal(got, want) {
			t.Fatal(got, err)
		}
	}
	check()
	for _, version := range []string{"", "v0.4.0"} {
		if _, err := onboard.InstallSkills(skills.FS, onboard.InstallOptions{Targets: []string{"claude", "codex"}, HomeDir: home, Version: version}); err != nil {
			t.Fatal(err)
		}
		check() // the text counts, not the version
	}
	manifest := filepath.Join(home, ".codex/skills/clivm/.clivm-skill-version")
	if err := os.WriteFile(manifest, []byte("version \"v0.4.0\"\nsha256 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("codex")
	if err := os.Remove(filepath.Join(home, ".claude/skills/clivm/.clivm-skill-version")); err != nil {
		t.Fatal(err)
	}
	check("claude", "codex")
}

func TestInstallAll(t *testing.T) {
	for _, scope := range []string{"home", "project"} {
		t.Run(scope, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			opts := onboard.InstallOptions{Targets: []string{"all", "codex"}, Version: "test"}
			want := map[string]string{
				"claude": filepath.Join(home, ".claude/skills/clivm"),
				"codex":  filepath.Join(home, ".codex/skills/clivm"),
				"agy":    filepath.Join(home, ".gemini/config/skills/clivm"),
				"zcode":  filepath.Join(home, ".zcode/skills/clivm"),
				"cursor": filepath.Join(home, ".cursor/skills/clivm"),
			}
			if scope == "project" {
				opts.ProjectDir = project
				want["claude"] = filepath.Join(project, ".claude/skills/clivm")
				want["codex"] = filepath.Join(project, ".agents/skills/clivm")
				want["agy"] = filepath.Join(project, ".agent/skills/clivm")
				want["cursor"] = filepath.Join(project, ".cursor/rules/clivm.mdc")
			}
			got, err := onboard.InstallSkills(skills.FS, opts)
			if err != nil || len(got) != len(want) {
				t.Fatal(got, err)
			}
			for _, r := range got {
				if r.Err != nil || !r.Changed || r.Path != want[r.Target] {
					t.Fatalf("%+v", r)
				}
				delete(want, r.Target)
				base, entry, prefix := r.Path, filepath.Join(r.Path, "SKILL.md"), ""
				if filepath.Ext(r.Path) == ".mdc" {
					base, entry, prefix = strings.TrimSuffix(r.Path, ".mdc"), r.Path, "clivm/"
				}
				skill := read(t, entry)
				for _, guide := range []string{"cognitive-hierarchy", "onboarding-and-templates", "recording-and-evidence", "share-and-handoff"} {
					rel := "references/" + guide + ".md"
					data, err := skills.FS.ReadFile("clivm/" + rel)
					if err != nil || read(t, filepath.Join(base, rel)) != string(data) || !strings.Contains(skill, "]("+prefix+rel+")") {
						t.Fatal("missing guide", guide, err)
					}
				}
				if !strings.Contains(read(t, filepath.Join(base, ".clivm-skill-version")), "sha256 ") {
					t.Fatal("manifest")
				}
			}
			sub, err := fs.Sub(skills.FS, "clivm")
			if err != nil {
				t.Fatal(err)
			}
			again, err := onboard.InstallSkills(sub, opts)
			if err != nil || len(again) != 5 {
				t.Fatal(again, err)
			}
			for _, r := range again {
				if r.Changed {
					t.Fatal("non-idempotent", r)
				}
			}
		})
	}
}

func TestInstallValidation(t *testing.T) {
	home := t.TempDir()
	opts := onboard.InstallOptions{HomeDir: home, Targets: []string{"codex", "unknown"}}
	if _, err := onboard.InstallSkills(skills.FS, opts); err == nil {
		t.Fatal("invalid target")
	}
	opts.Targets = []string{"codex"}
	if _, err := onboard.InstallSkills(fstest.MapFS{}, opts); err == nil {
		t.Fatal("empty bundle")
	}
	if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
		t.Fatal("partial install", files, err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(home, ".codex")); err != nil {
		t.Skip(err)
	}
	if _, err := onboard.InstallSkills(skills.FS, opts); err == nil {
		t.Fatal("escaped install root")
	}
}
