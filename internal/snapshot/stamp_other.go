//go:build !darwin && !linux

package snapshot

import "os"

// Without a change time a stamp cannot prove a file unchanged, so every
// restore reads every file.
func stampOf(os.FileInfo) (fileStamp, bool) { return fileStamp{}, false }
