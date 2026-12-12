// Package onboard prepares local CLIVM recipes and agent skills without
// executing repository code, running a build or contacting the daemon.
package onboard

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	p "clivm/internal/protocol"
)

type ProjectScan struct {
	RootDir    string
	Frameworks []string
	Recipes    []Recipe
	Notes      []string
}

type Recipe struct {
	p.EnvironmentRecipe
	BuildCmd string
}

var (
	appID      = regexp.MustCompile(`\bapplicationId\s*=?\s*["']([\w.-]+)["']`)
	namespace  = regexp.MustCompile(`\bnamespace\s*=?\s*["']([\w.-]+)["']`)
	manifestID = regexp.MustCompile(`\bpackage\s*=\s*["']([\w.-]+)["']`)
	bundleID   = regexp.MustCompile(`<key>\s*CFBundleIdentifier\s*</key>\s*<string>\s*([\w.-]+)\s*</string>`)
	xcodeID    = regexp.MustCompile(`\bPRODUCT_BUNDLE_IDENTIFIER\s*=\s*"?([\w.-]+)"?\s*;`)
	harmonyID  = regexp.MustCompile(`\bbundleName["']?\s*:\s*["']([\w.-]+)["']`)
	comments   = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
)

func match(re *regexp.Regexp, s string) string {
	if parts := re.FindStringSubmatch(s); parts != nil {
		return parts[1]
	}
	return ""
}

type detection struct {
	android, ios, mac, harmony, xcode      bool
	flutter, native, expo, electron, tauri bool
	gradleID, ns, manifest, androidRoot    string
	iosID, macID, hapID, desktopID         string
}

func (d *detection) packageJSON(data []byte) {
	var pkg struct {
		Dependencies, DevDependencies map[string]json.RawMessage
		Build                         struct{ AppID string }
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	for _, deps := range []map[string]json.RawMessage{pkg.Dependencies, pkg.DevDependencies} {
		d.native = d.native || deps["react-native"] != nil
		d.expo = d.expo || deps["expo"] != nil
		if deps["electron"] != nil {
			d.electron = true
			d.desktopID = first(d.desktopID, pkg.Build.AppID)
		}
	}
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ScanProject inspects markers at the root and in up to three directory
// levels. Never follow symlinks or read arbitrary source files.
func ScanProject(rootDir string) (ProjectScan, error) {
	scan := ProjectScan{RootDir: rootDir}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return scan, err
	}
	defer root.Close()
	var d detection
	dirs := map[string]bool{}
	err = fs.WalkDir(root.FS(), ".", func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if file == "." || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		name := entry.Name()
		dir := path.Dir(file)
		isMac := strings.Contains("/"+strings.ToLower(file)+"/", "/macos/") || strings.Contains(strings.ToLower(name), "macos")
		if entry.IsDir() {
			switch name {
			case ".git", "node_modules", "build", ".build", "DerivedData", "vendor":
				return fs.SkipDir
			}
			if strings.Count(file, "/") >= 3 {
				return fs.SkipDir
			}
			if dir == "." {
				dirs[file] = true
			}
		}
		if strings.HasSuffix(name, ".xcodeproj") || strings.HasSuffix(name, ".xcworkspace") {
			if isMac {
				d.mac = true
			} else {
				d.xcode = true
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		switch name {
		case "pubspec.yaml":
			d.flutter = true
			return nil
		case "oh-package.json5":
			d.harmony = true
			return nil
		case "build.gradle", "build.gradle.kts":
			if path.Base(dir) != "app" {
				return nil
			}
		case "app.json5":
			if path.Base(dir) != "AppScope" {
				return nil
			}
		case "tauri.conf.json":
			if path.Base(dir) != "src-tauri" {
				return nil
			}
		case "AndroidManifest.xml", "Info.plist", "project.pbxproj", "Package.swift", "package.json":
		default:
			return nil
		}
		f, err := root.Open(file)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(f, 2<<20))
		f.Close()
		if err != nil {
			return err
		}
		body := string(data)
		switch name {
		case "AndroidManifest.xml":
			d.android = true
			d.manifest = first(d.manifest, match(manifestID, body))
		case "build.gradle", "build.gradle.kts":
			d.android = true
			body = comments.ReplaceAllString(body, "")
			id, ns := match(appID, body), match(namespace, body)
			if d.gradleID == "" && (id != "" || d.ns == "") {
				d.androidRoot = path.Dir(dir)
				d.gradleID, d.ns = id, ns
			}
		case "Info.plist", "project.pbxproj":
			id := first(match(bundleID, body), match(xcodeID, body))
			if isMac || strings.Contains(body, "MacOSX") || strings.Contains(body, "SDKROOT = macosx") {
				d.mac = true
				d.macID = first(d.macID, id)
			} else {
				d.ios = true
				d.iosID = first(d.iosID, id)
			}
		case "Package.swift":
			ios := strings.Contains(body, ".iOS")
			d.ios = d.ios || ios
			d.mac = d.mac || !ios || strings.Contains(body, ".macOS")
		case "app.json5":
			d.harmony = true
			d.hapID = match(harmonyID, comments.ReplaceAllString(body, ""))
		case "package.json":
			d.packageJSON(data)
		case "tauri.conf.json":
			d.tauri = true
			var cfg struct {
				Identifier string
				Tauri      struct{ Bundle struct{ Identifier string } }
			}
			if json.Unmarshal(data, &cfg) == nil {
				d.desktopID = first(cfg.Identifier, cfg.Tauri.Bundle.Identifier, d.desktopID)
			}
		}
		return nil
	})
	if err != nil {
		return scan, err
	}
	d.flutter = d.flutter && (dirs["android"] || dirs["ios"] || dirs["macos"])
	d.suggest(&scan, dirs)
	return scan, nil
}

func (d detection) suggest(scan *ProjectScan, dirs map[string]bool) {
	add := func(os p.TargetOS, id, artifact, cmd string) {
		scan.Recipes = append(scan.Recipes, Recipe{p.EnvironmentRecipe{Name: "app-" + string(os), Target: os, AppID: id, ArtifactPath: artifact}, cmd})
	}
	if d.flutter {
		scan.Frameworks = append(scan.Frameworks, "Flutter")
		scan.Notes = append(scan.Notes, "Check Flutter semantics and native nodes together with clivm ui --interactive.")
		d.android = d.android || dirs["android"]
		d.ios = d.ios || dirs["ios"]
		d.mac = d.mac || dirs["macos"]
	}
	if d.native {
		scan.Frameworks = append(scan.Frameworks, "React Native")
	}
	if d.expo {
		scan.Frameworks = append(scan.Frameworks, "Expo")
	}
	if d.native || d.expo {
		d.android, d.ios = true, true
	}
	if d.android {
		cmd, apk := "./gradlew assembleDebug", "app/build/outputs/apk/debug/app-debug.apk"
		if d.flutter {
			cmd, apk = "flutter build apk --debug", "build/app/outputs/flutter-apk/app-debug.apk"
		} else if d.androidRoot == "android" || dirs["android"] && d.androidRoot == "" {
			cmd, apk = "cd android && ./gradlew assembleDebug", "android/"+apk
		} else if d.androidRoot != "" && d.androidRoot != "." {
			apk = path.Join(d.androidRoot, apk)
			scan.Notes = append(scan.Notes, "Run Gradle from the directory containing the app module.")
		} else if d.expo && !dirs["android"] {
			cmd, apk = "", ""
		}
		add(p.TargetAndroid, first(d.gradleID, d.ns, d.manifest), apk, cmd)
	}
	if d.ios || (d.xcode && !d.mac) {
		cmd, app := "xcodebuild -sdk iphonesimulator -configuration Debug build", ""
		if d.flutter {
			cmd, app = "flutter build ios --simulator --debug", "build/ios/iphonesimulator/Runner.app"
		}
		add(p.TargetIOS, d.iosID, app, cmd)
	}
	if d.harmony {
		add(p.TargetHarmonyOS, d.hapID, "entry/build/default/outputs/default/entry-default-signed.hap", "hvigorw assembleHap")
	}
	cmd := "xcodebuild -sdk macosx -configuration Debug build"
	if d.flutter {
		cmd = "flutter build macos --debug"
	}
	if d.electron {
		scan.Frameworks = append(scan.Frameworks, "Electron")
		cmd = "npm run build"
	}
	if d.tauri {
		scan.Frameworks = append(scan.Frameworks, "Tauri")
		cmd = "cargo tauri build"
	}
	if d.mac || d.electron || d.tauri {
		add(p.TargetMacOS, first(d.macID, d.desktopID), "", cmd)
	}
	if d.electron || d.tauri {
		add(p.TargetWindows, d.desktopID, "", cmd)
	}
}
