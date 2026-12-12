package hotdeploy

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
)

type artifactKey struct{ endpoint, appID string }

// ArtifactCache is safe for concurrent use. Its zero value is ready to use.
// Scope endpoint to a session or device epoch. Invalidate on reset or uninstall.
type ArtifactCache struct {
	mu     sync.RWMutex
	hashes map[artifactKey]string
}

func NewArtifactCache() *ArtifactCache { return &ArtifactCache{} }

func validHash(hash string) bool {
	if len(hash) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// RecordInstalled must be called only after a successful installation.
func (c *ArtifactCache) RecordInstalled(endpoint, appID, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := artifactKey{endpoint, appID}
	if endpoint == "" || appID == "" || !validHash(hash) {
		delete(c.hashes, key)
		return
	}
	if c.hashes == nil {
		c.hashes = make(map[artifactKey]string)
	}
	c.hashes[key] = strings.ToLower(hash)
}

func (c *ArtifactCache) Invalidate(endpoint, appID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.hashes, artifactKey{endpoint, appID})
}

// ShouldSkipInstall reuses a precomputed SHA-256. On Unchanged, the caller
// only needs to restart or foreground the application via its device adapter.
func (c *ArtifactCache) ShouldSkipInstall(endpoint, appID, hash string) SyncReport {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return SyncReport{BuildHash: hash, Unchanged: validHash(hash) && strings.EqualFold(c.hashes[artifactKey{endpoint, appID}], hash)}
}
