// Package skills bundles CLIVM's agent instructions with the CLI.
package skills

import "embed"

// FS includes the clivm directory so callers can pass it directly to onboard.InstallSkills.
//
//go:embed clivm/* clivm/references/*
var FS embed.FS
