package backend

import "time"

// upstreamAuthSnapshot is one consistent read of an upstream's authentication
// state. UserID and AccessToken are written together by setOnline, so reading
// them separately can pair the user ID of one login with the token of another.
// Every outbound request that needs both must take one snapshot instead.
type upstreamAuthSnapshot struct {
	UserID              string
	AccessToken         string
	Compatibility       playbackIdentityAuth
	Generation          uint64
	ConfigRevision      string
	ConfiguredPrincipal string
}

// authSnapshot reads UserID and AccessToken under a single RLock.
func (c *UpstreamClient) authSnapshot() upstreamAuthSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return upstreamAuthSnapshot{UserID: c.UserID, AccessToken: c.AccessToken, Compatibility: c.authCompatibility, Generation: c.authGeneration, ConfigRevision: playbackConfigRevisionLocked(c), ConfiguredPrincipal: playbackAuthPrincipal(c.Config, c.UserID)}
}

// clientUserID returns the upstream's real user ID for single-field reads in
// handlers. Code that needs the user ID and the token together must use
// authSnapshot instead of calling this twice.
func (c *UpstreamClient) clientUserID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.UserID
}

// serverIndexValue returns the upstream's configured index. ServerIndex is set
// once at construction and never mutated, so no lock is needed.
func (c *UpstreamClient) serverIndexValue() int {
	return c.ServerIndex
}
func (c *UpstreamClient) setOnline(token, userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authGeneration++
	c.authCompatibility = playbackIdentityAuth{}
	c.AccessToken = token
	c.UserID = userID
	c.Online = true
	c.LastError = ""
}

func (c *UpstreamClient) setOffline(message string) {
	c.setOfflineIfCurrent(message, nil)
}

func (c *UpstreamClient) setOfflineIfCurrent(message string, auth *upstreamAuthSnapshot) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if auth != nil && (c.authGeneration != auth.Generation || c.AccessToken != auth.AccessToken) {
		return false
	}
	c.authGeneration++
	c.authCompatibility = playbackIdentityAuth{}
	c.Online = false
	c.LastError = message
	return true
}

// The old client is read once under its lock. The replacement has not yet
// been published, so the attestation and credential move as one unit.
func (next *UpstreamClient) inheritLogin(old *UpstreamClient) {
	if old == nil || next.ID == "" || next.ID != old.ID {
		return
	}
	old.mu.RLock()
	defer old.mu.RUnlock()
	a, b := old.Config, next.Config
	if old.BaseURL != next.BaseURL || a.Username != b.Username || a.Password != b.Password || a.APIKey != b.APIKey || residentIdentityChanged(old, next) ||
		playbackConfigRevisionLocked(old) != playbackConfigRevisionLocked(next) {
		return
	}
	next.AccessToken, next.UserID = old.AccessToken, old.UserID
	next.Online, next.LastError = old.Online, old.LastError
	next.authGeneration, next.authCompatibility = old.authGeneration, old.authCompatibility
}

// A delayed response can outlive Reload. Resolve and invalidate the matching
// credential under the pool lock, then release all locks before login.
func (p *UpstreamPool) beginAuthRecovery(source *UpstreamClient, auth upstreamAuthSnapshot) *UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, c := range p.clients {
		if c == nil || c != source && (source.ID == "" || c.ID != source.ID) {
			continue
		}
		c.recoveryMu.Lock()
		defer c.recoveryMu.Unlock()
		if time.Since(c.lastRecovery) < recoveryDebounce || !c.setOfflineIfCurrent("upstream auth expired", &auth) {
			return nil
		}
		c.lastRecovery = time.Now()
		return c
	}
	return nil
}
