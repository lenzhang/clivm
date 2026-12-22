//go:build !darwin && !linux

package harmony

import "errors"

func mapShared(string) ([]byte, error) { return nil, errors.ErrUnsupported }
func unmapShared([]byte) error         { return nil }
func removeShared(string) error        { return errors.ErrUnsupported }
