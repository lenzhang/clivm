//go:build !unix

package storage

// Prefer a thin overlay when device identity is unknown.
func SameFilesystem(a, b string) bool { return false }
