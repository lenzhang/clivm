// Package upgrade checks and installs verified CLIVM releases.
package upgrade

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"clivm/internal/version"
)

type Options struct {
	Repo, TargetVersion, DestDir      string
	CheckOnly, Force                  bool
	RefreshSkills, RestartIdleDaemons bool

	HTTPClient                   *http.Client
	APIBase, DownloadBase        string
	GOOS, GOARCH, CurrentVersion string
}

// DefaultOptions enables the two optional post-install steps.
func DefaultOptions() Options {
	return Options{RefreshSkills: true, RestartIdleDaemons: true, Force: os.Getenv("CLIVM_FORCE") == "1"}
}

type BusyDaemon struct {
	Socket   string `json:"socket"`
	Sessions int    `json:"sessions"`
}

type Report struct {
	CurrentVersion   string       `json:"current_version"`
	TargetVersion    string       `json:"target_version"`
	UpgradeAvailable bool         `json:"upgrade_available"`
	Installed        bool         `json:"installed"`
	DestDir          string       `json:"dest_dir,omitempty"`
	RefreshedSkills  []string     `json:"refreshed_skills,omitempty"`
	RestartedDaemons []string     `json:"restarted_daemons,omitempty"`
	BusyDaemons      []BusyDaemon `json:"busy_daemons,omitempty"`
	Warnings         []string     `json:"warnings,omitempty"`
}

var (
	repoPattern = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)
	tagPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]*$`)
)

func Run(ctx context.Context, opts Options) (Report, error) {
	opts.Repo = cmp.Or(opts.Repo, os.Getenv("CLIVM_REPO"), "lenzhang/clivm")
	opts.APIBase = strings.TrimRight(cmp.Or(opts.APIBase, "https://api.github.com"), "/")
	opts.DownloadBase = strings.TrimRight(cmp.Or(opts.DownloadBase, "https://github.com"), "/")
	opts.GOOS = cmp.Or(opts.GOOS, runtime.GOOS)
	opts.GOARCH = cmp.Or(opts.GOARCH, runtime.GOARCH)
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 2 * time.Minute}
	}

	r := Report{CurrentVersion: cmp.Or(opts.CurrentVersion, version.Version), TargetVersion: opts.TargetVersion}
	if !repoPattern.MatchString(opts.Repo) {
		return r, fmt.Errorf("invalid repository %q (expected owner/name)", opts.Repo)
	}
	if r.TargetVersion == "" {
		tag, err := opts.latest(ctx)
		if err != nil {
			return r, err
		}
		r.TargetVersion = tag
	}
	if !tagPattern.MatchString(r.TargetVersion) {
		return r, fmt.Errorf("invalid release tag %q", r.TargetVersion)
	}
	order, comparable := version.CompareSemver(r.CurrentVersion, r.TargetVersion)
	r.UpgradeAvailable = r.CurrentVersion != r.TargetVersion && (!comparable || order < 0)
	// Never downgrade to an older "latest". An explicit pin can select an older release.
	olderLatest := order > 0 && opts.TargetVersion == ""
	alreadyInstalled := r.CurrentVersion == r.TargetVersion && !opts.Force
	if opts.CheckOnly || olderLatest || alreadyInstalled {
		return r, nil
	}
	if opts.DestDir != "" {
		if err := checkWrapper(opts.DestDir, opts.Force); err != nil {
			return r, err
		}
	}
	data, err := opts.download(ctx, r.TargetVersion)
	if err != nil {
		return r, err
	}
	stage, err := stagingDir(opts.DestDir)
	if err != nil {
		return r, err
	}
	defer os.RemoveAll(stage)
	r.DestDir = filepath.Dir(stage)
	files, err := extract(stage, data, opts.GOOS)
	if err != nil {
		return r, err
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	if err := install(stage, r.DestDir, files, opts.Force); err != nil {
		return r, err
	}
	r.Installed = true
	if opts.RefreshSkills {
		r.refreshSkills(stage)
	}
	if opts.RestartIdleDaemons {
		r.restartDaemons(ctx)
	}
	return r, nil
}

// Try creating the actual staging directory to test writability, only after
// verification. A check or a bad checksum must leave no files behind.
func stagingDir(dest string) (string, error) {
	const pattern = ".clivm-upgrade-*"
	if dest == "" {
		if exe, err := os.Executable(); err == nil {
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}
			if stage, err := os.MkdirTemp(filepath.Dir(exe), pattern); err == nil {
				return stage, nil
			}
		}
		dest = os.Getenv("CLIVM_BIN_DIR")
		if dest == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dest = filepath.Join(home, ".local", "bin")
		}
	}
	if err := os.MkdirAll(dest, 0755); err != nil {
		return "", err
	}
	return os.MkdirTemp(dest, pattern)
}

func (o Options) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s exceeds %d bytes", url, limit)
	}
	return data, nil
}

func (o Options) latest(ctx context.Context) (string, error) {
	data, err := o.get(ctx, o.APIBase+"/repos/"+o.Repo+"/releases/latest", 1<<20)
	if err == nil {
		var release struct {
			Tag string `json:"tag_name"`
		}
		if json.Unmarshal(data, &release) == nil && release.Tag != "" {
			return release.Tag, nil
		}
		err = errors.New("missing release tag in GitHub response")
	}

	// Public release redirects also work when the API quota is exhausted.
	hc := *o.HTTPClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, o.DownloadBase+"/"+o.Repo+"/releases/latest", nil)
	if reqErr != nil {
		return "", reqErr
	}
	resp, reqErr := hc.Do(req)
	if reqErr != nil {
		return "", errors.Join(err, reqErr)
	}
	defer resp.Body.Close()
	if loc, e := resp.Location(); e == nil && resp.StatusCode/100 == 3 {
		if _, tag, ok := strings.Cut(loc.Path, "/releases/tag/"); ok && tag != "" {
			return tag, nil
		}
	}
	return "", fmt.Errorf("cannot resolve latest release (%w), redirect returned %s", err, resp.Status)
}

func (o Options) download(ctx context.Context, tag string) ([]byte, error) {
	archive := "clivm_" + o.GOOS + "_" + o.GOARCH
	if o.GOOS == "windows" {
		archive += ".zip"
	} else {
		archive += ".tar.gz"
	}
	base := o.DownloadBase + "/" + o.Repo + "/releases/download/" + tag + "/"
	checks, err := o.get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return nil, err
	}
	var expected string
	for line := range strings.SplitSeq(string(checks), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == archive {
			if expected != "" {
				return nil, fmt.Errorf("duplicate checksum for %s", archive)
			}
			expected = fields[0]
		}
	}
	if len(expected) != sha256.Size*2 {
		return nil, fmt.Errorf("missing or invalid SHA-256 checksum for %s", archive)
	}
	data, err := o.get(ctx, base+archive, 256<<20)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(expected, fmt.Sprintf("%x", sha256.Sum256(data))) {
		return nil, fmt.Errorf("SHA-256 mismatch for %s", archive)
	}
	return data, nil
}
