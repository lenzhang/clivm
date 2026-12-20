package snapshot

import (
	"context"
	"os"
	"sync"
)

// fileStamp identifies a file's content while the file is unchanged. A write
// changes its modification and change times, and nothing can set the change
// time back.
type fileStamp struct {
	dev, ino     uint64
	size         int64
	mtime, ctime int64
}

// hashes remembers the digest of each snapshot file while it is unchanged,
// so a restore need not read a whole disk image again. Files are known by
// device and inode, and renaming the staging directory changes neither them
// nor its files' change times, so a digest taken while saving still holds
// for the first restore.
type hashes struct {
	mu   sync.Mutex
	byID map[[2]uint64]hashed
}

type hashed struct {
	stamp fileStamp
	sum   string
}

// digest returns the SHA-256 and size of path. A nil h reads every time.
func (h *hashes) digest(ctx context.Context, path string) (string, int64, error) {
	if h == nil {
		return digest(ctx, path)
	}
	before, ok := stat(path)
	if ok {
		h.mu.Lock()
		known, hit := h.byID[[2]uint64{before.dev, before.ino}]
		h.mu.Unlock()
		if hit && known.stamp == before {
			return known.sum, before.size, nil
		}
	}
	sum, n, err := digest(ctx, path)
	if err != nil || !ok {
		return sum, n, err
	}
	// Remember only a file that did not change while it was read.
	if after, ok := stat(path); ok && after == before && n == before.size {
		h.mu.Lock()
		if h.byID == nil {
			h.byID = map[[2]uint64]hashed{}
		}
		h.byID[[2]uint64{before.dev, before.ino}] = hashed{before, sum}
		h.mu.Unlock()
	}
	return sum, n, nil
}

func stat(path string) (fileStamp, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return fileStamp{}, false
	}
	return stampOf(fi)
}
