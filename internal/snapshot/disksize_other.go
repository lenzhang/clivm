//go:build !darwin && !linux

package snapshot

import "os"

func diskSize(fi os.FileInfo) int64 { return fi.Size() }
