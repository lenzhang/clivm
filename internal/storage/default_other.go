//go:build !darwin || !cgo

package storage

func NewDriver() Driver { return copyDriver{} }
