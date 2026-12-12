package storage

import "context"

// Method identifies the underlying Copy-on-Write or copy mechanism used.
type Method string

const (
	MethodAPFSClone   Method = "apfs_clonefile"
	MethodReflink     Method = "reflink"
	MethodQCOW2       Method = "qcow2_overlay"
	MethodRegularCopy Method = "regular_copy"
)

// CloneReport records how a template or disk artifact was forked.
type CloneReport struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
	Method     Method `json:"method"`
	DurationMS int64  `json:"duration_ms"`
}

// Driver abstracts host-filesystem CoW cloning (APFS clonefile on macOS,
// Btrfs/XFS FICLONE on Linux, qcow2 backing overlays, and safe copy fallback).
type Driver interface {
	Name() string
	SupportsCoW(path string) bool
	CloneFile(ctx context.Context, src, dst string) (CloneReport, error)
	CloneDir(ctx context.Context, srcDir, dstDir string) (CloneReport, error)
}
