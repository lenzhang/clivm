//go:build !linux || !arm64

package unixnu

import "clivm/internal/storage"

func defaultStorage() storage.Driver { return storage.NewDriver() }
