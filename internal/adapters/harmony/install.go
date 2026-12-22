package harmony

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"

	provider "clivm/internal/providers/harmony"
)

// maxManifestBytes bounds the manifest read: module.json is small, and a
// crafted or corrupt entry must not make the deploy hang or bloat memory.
const maxManifestBytes = 1 << 20 // 1 MiB

// HapBundleName reports the bundle a HAP package declares, from module.json
// (stage model) or config.json (older FA packages). It returns "" when the
// artifact is not a readable zip or declares no usable name, so callers keep
// the app id they were given instead of guessing.
func HapBundleName(artifact string) string {
	z, err := zip.OpenReader(artifact)
	if err != nil {
		return ""
	}
	defer z.Close()
	for _, name := range [...]string{"module.json", "config.json"} {
		f, err := z.Open(name)
		if err != nil {
			continue
		}
		// One byte past the bound proves the entry is too large without
		// reading all of it.
		b, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
		f.Close()
		if err != nil || len(b) > maxManifestBytes {
			continue
		}
		var manifest struct {
			App struct {
				BundleName string `json:"bundleName"`
			} `json:"app"`
		}
		if json.Unmarshal(b, &manifest) == nil && identifier.MatchString(manifest.App.BundleName) {
			return manifest.App.BundleName
		}
	}
	return ""
}

// InstallError describes a rejected package, including failures reported with exit status zero.
type InstallError struct {
	ExitError   error
	Code        string
	Permissions []string
	Summary     string
}

func (e *InstallError) Unwrap() error { return e.ExitError }

func (e *InstallError) Error() string {
	var details []string
	if e.Code != "" {
		details = append(details, "code:"+e.Code)
	}
	if len(e.Permissions) > 0 {
		details = append(details, "permissions: "+strings.Join(e.Permissions, ", "))
	}
	if e.ExitError != nil {
		details = append(details, installSummary(cleanInstallOutput(e.ExitError.Error())))
	}
	msg := "hdc install failed"
	if len(details) > 0 {
		msg += " (" + strings.Join(details, ", ") + ")"
	}
	if e.Summary != "" {
		msg += ": " + e.Summary
	}
	return msg
}

var (
	ansiEscape        = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)
	installFailure    = regexp.MustCompile(`(?i)failed to install|\berror\s*:|\[fail\]`)
	installSuccess    = regexp.MustCompile(`(?i)\bsuccess(?:ful(?:ly)?)?\b`)
	installCode       = regexp.MustCompile(`(?i)\bcode\s*[:=]\s*([0-9]+)\b`)
	installPermission = regexp.MustCompile(`\bohos\.permission\.[A-Z0-9_]+\b`)
)

func cleanInstallOutput(s string) string {
	s = ansiEscape.ReplaceAllString(s, "")
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}), " ")
}

func installSummary(s string) string {
	const limit = 600
	if len(s) <= limit {
		return s
	}
	// Drop verbose transfer progress before trimming the rejection itself.
	if at := installFailure.FindStringIndex(s); at != nil {
		s = s[at[0]:]
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	const tail = limit / 3
	return string(r[:limit-tail-1]) + "…" + string(r[len(r)-tail:])
}

func parseInstallResult(out []byte, err error) error {
	text := cleanInstallOutput(string(out))
	if err == nil && !installFailure.MatchString(text) && installSuccess.MatchString(text) {
		return nil
	}
	var hdcErr *provider.HDCError
	if errors.As(err, &hdcErr) {
		err = hdcErr.ExitError // The combined output is already in out.
	}
	e := &InstallError{ExitError: err, Summary: installSummary(text)}
	if text == "" && err == nil {
		e.Summary = "hdc did not confirm installation"
	}
	if match := installCode.FindStringSubmatch(text); match != nil {
		e.Code = match[1]
	}
	seen := make(map[string]bool)
	for _, perm := range installPermission.FindAllString(text, -1) {
		if !seen[perm] {
			seen[perm] = true
			e.Permissions = append(e.Permissions, perm)
		}
	}
	return e
}
