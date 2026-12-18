// Package version holds build metadata shared by clivm and clivmd.
package version

import (
	"cmp"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
)

// Release builds set these with go build -ldflags -X.
var (
	Version   = "dev"
	Commit    = ""
	BuildDate = ""
)

type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date,omitempty"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
}

func Current() Info {
	info := Info{Version, Commit, BuildDate, runtime.GOOS, runtime.GOARCH}
	if Version == "dev" && Commit == "" {
		if build, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range build.Settings {
				if setting.Key == "vcs.revision" {
					info.Commit = setting.Value
				}
			}
		}
	}
	return info
}

var releaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// CompareSemver returns -1, 0 or 1 for two stable vMAJOR.MINOR.PATCH tags.
// Compare digit counts first so even very large components cannot overflow.
func CompareSemver(a, b string) (int, bool) {
	x, y := releaseTag.FindStringSubmatch(a), releaseTag.FindStringSubmatch(b)
	if x == nil || y == nil {
		return 0, false
	}
	for i := 1; i <= 3; i++ {
		if d := cmp.Compare(len(x[i]), len(y[i])); d != 0 {
			return d, true
		}
		if d := strings.Compare(x[i], y[i]); d != 0 {
			return d, true
		}
	}
	return 0, true
}
