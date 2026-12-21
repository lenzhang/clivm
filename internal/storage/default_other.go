//go:build !darwin && !linux

package storage

func NewDriver() Driver { return copyDriver{} }
