//go:build !darwin

package storage

func NewDriver() Driver { return copyDriver{} }
