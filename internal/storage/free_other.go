//go:build !darwin && !linux

package storage

// FreeBytes reports that the free space is unknown.
func FreeBytes(string) (uint64, bool) { return 0, false }
