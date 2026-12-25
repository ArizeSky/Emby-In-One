package backend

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

func (c *UpstreamClient) setOfflineIfCurrent(message string, generation *uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != nil && c.authGeneration != *generation {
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
	if old.BaseURL != next.BaseURL || a.Username != b.Username || a.Password != b.Password || a.APIKey != b.APIKey || a.SpoofClient != b.SpoofClient || residentIdentityChanged(old, next) {
		return
	}
	if b.SpoofClient == "custom" && (a.CustomUserAgent != b.CustomUserAgent || a.CustomClient != b.CustomClient || a.CustomClientVersion != b.CustomClientVersion || a.CustomDeviceName != b.CustomDeviceName || a.CustomDeviceId != b.CustomDeviceId) {
		return
	}
	next.AccessToken, next.UserID = old.AccessToken, old.UserID
	next.Online, next.LastError = old.Online, old.LastError
	next.authGeneration, next.authCompatibility = old.authGeneration, old.authCompatibility
}
