package backend

// Tokens never expire — removed by explicit logout, admin password reset, or manual revocation.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type tokenInfo struct {
	UserID         string   `json:"userId"`
	Username       string   `json:"username"`
	Role           string   `json:"role"`
	AllowedServers []string `json:"allowedServers,omitempty"`
	CreatedAt      int64    `json:"createdAt"`
	// CredentialVersion is the local user's persisted credential generation at
	// the moment this token was issued (User.CredentialVersion). A token that
	// carries an older generation than the account's current one is stale even
	// if it survived in tokens.json: the generation lives in the users table, so
	// the invalidation also holds after a restart. nil means the field is absent:
	// the token predates the binding and is migrated once at first use (see
	// UserTokenCredentialCurrent). Administrator tokens use AdminCredentialHash.
	CredentialVersion *int64 `json:"credentialVersion,omitempty"`
	// AdminCredentialHash binds an administrator token to the credential it was
	// issued against. A committed admin password change therefore rejects the old
	// token on the next request even when the tokens.json revocation could not be
	// written, and after a restart.
	AdminCredentialHash string `json:"adminCredentialHash,omitempty"`
}

func (t *tokenInfo) UnmarshalJSON(data []byte) error {
	type rawTokenInfo struct {
		UserID              string          `json:"userId"`
		Username            string          `json:"username"`
		Role                string          `json:"role"`
		AllowedServers      json.RawMessage `json:"allowedServers,omitempty"`
		CreatedAt           int64           `json:"createdAt"`
		CredentialVersion   *int64          `json:"credentialVersion,omitempty"`
		AdminCredentialHash string          `json:"adminCredentialHash,omitempty"`
	}
	var raw rawTokenInfo
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.UserID = raw.UserID
	t.Username = raw.Username
	t.Role = raw.Role
	t.CreatedAt = raw.CreatedAt
	t.CredentialVersion = raw.CredentialVersion
	t.AdminCredentialHash = raw.AdminCredentialHash

	if len(raw.AllowedServers) > 0 && string(raw.AllowedServers) != "null" {
		var strServers []string
		if err := json.Unmarshal(raw.AllowedServers, &strServers); err == nil {
			t.AllowedServers = strServers
		} else {
			var intServers []int
			if err := json.Unmarshal(raw.AllowedServers, &intServers); err == nil {
				t.AllowedServers = make([]string, len(intServers))
				for i, idx := range intServers {
					t.AllowedServers[i] = fmt.Sprintf("server-%d", idx)
				}
			}
		}
	}
	return nil
}

type AuthManager struct {
	mu          sync.RWMutex
	configStore *ConfigStore
	identity    *ClientIdentityService
	logger      *Logger
	tokenFile   string
	proxyUserID string
	tokens      map[string]tokenInfo
	// legacyTokenMu serializes the one-time migration of tokens that predate
	// credential-version binding, so two concurrent requests carrying the same
	// old token cannot both rewrite tokens.json or observe a half-done migration.
	legacyTokenMu sync.Mutex
	// legacyMigrationNotices records tokens whose migration outcome was already
	// reported, so a stale token on a hot path does not flood the log on every
	// request. Guarded by legacyTokenMu. Values are empty markers; no token or
	// credential value is ever stored in an error message.
	legacyMigrationNotices map[string]struct{}
}

// adminCredentialFingerprint derives the non-reversible binding stored in an
// administrator token. It hashes the stored password hash, so the token file
// never carries a directly usable credential while the fingerprint still changes
// whenever the password does.
func adminCredentialFingerprint(hashedPassword string) string {
	sum := sha256.Sum256([]byte("eio-admin-credential-v1\x00" + hashedPassword))
	return hex.EncodeToString(sum[:])
}

func NewAuthManager(configStore *ConfigStore, identity *ClientIdentityService, logger *Logger) (*AuthManager, error) {
	cfg := configStore.Snapshot()
	tokenFile := filepath.Join(cfg.DataDir, "tokens.json")
	if tokenFile == "" || tokenFile == "." || tokenFile == string(filepath.Separator) {
		tokenFile = filepath.Join(defaultDataDir(), "tokens.json")
	}
	// Warm the timing equalizer: leaving it to first use would make the very first
	// unknown-username login the slowest one, which is itself a signal.
	dummyPasswordHash()

	manager := &AuthManager{
		configStore: configStore,
		identity:    identity,
		logger:      logger,
		tokenFile:   tokenFile,
		tokens:      map[string]tokenInfo{},
		proxyUserID: randomHex(16),
	}
	if err := manager.ensureAdminPasswordHashed(); err != nil {
		return nil, err
	}
	if err := manager.load(); err != nil {
		return nil, err
	}
	if err := manager.save(); err != nil {
		return nil, err
	}
	return manager, nil
}

func (m *AuthManager) ensureAdminPasswordHashed() error {
	cfg := m.configStore.Snapshot()
	if IsHashedPassword(cfg.Admin.Password) {
		return nil
	}
	hashed, err := HashPassword(cfg.Admin.Password)
	if err != nil {
		return err
	}
	if err := m.configStore.Mutate(func(config *Config) error {
		config.Admin.Password = hashed
		return nil
	}); err != nil {
		return err
	}
	return m.configStore.Save()
}

func (m *AuthManager) load() error {
	if err := os.MkdirAll(filepath.Dir(m.tokenFile), 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(m.tokenFile)
	if err != nil {
		if os.IsNotExist(err) {
			if m.logger != nil {
				m.logger.Infof("Token file not found, starting fresh: %s", m.tokenFile)
			}
			return nil
		}
		return err
	}
	payload := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	if rawProxy, ok := payload["_proxyUserId"]; ok {
		_ = json.Unmarshal(rawProxy, &m.proxyUserID)
		delete(payload, "_proxyUserId")
	}
	cfg := m.configStore.Snapshot()
	// Legacy administrator tokens (tokens.json written before the credential
	// binding existed) are migrated once, at load: the fingerprint of the
	// credential the running server was configured with is bound to them and
	// NewAuthManager's save() below persists it. This keeps upgrades from logging
	// the administrator out, while any later password change invalidates them.
	// If that persistence write fails, NewAuthManager returns the error and the
	// server does not start with an unpersisted binding (fail closed, not open).
	adminFingerprint := adminCredentialFingerprint(cfg.Admin.Password)
	legacyAdminTokens := 0
	for token, rawToken := range payload {
		var info tokenInfo
		if err := json.Unmarshal(rawToken, &info); err == nil {
			if info.Role == "" && info.UserID == m.proxyUserID {
				info.Role = "admin"
			}
			if info.Role == "admin" && info.AdminCredentialHash == "" {
				info.AdminCredentialHash = adminFingerprint
				legacyAdminTokens++
			}
			for i, s := range info.AllowedServers {
				var oldIdx int
				if n, _ := fmt.Sscanf(s, "server-%d", &oldIdx); n == 1 {
					if oldIdx >= 0 && oldIdx < len(cfg.Upstream) && cfg.Upstream[oldIdx].ID != "" {
						info.AllowedServers[i] = cfg.Upstream[oldIdx].ID
					}
				}
			}
			m.tokens[token] = info
		}
	}
	if m.logger != nil {
		m.logger.Infof("Loaded %d proxy token(s) from %s", len(m.tokens), m.tokenFile)
		if legacyAdminTokens > 0 {
			m.logger.Infof("Bound %d legacy administrator token(s) to the current admin credential; the migration is persisted before the server starts serving", legacyAdminTokens)
		}
	}
	return nil
}

func (m *AuthManager) save() error {
	// Hold the write lock across the snapshot AND the file write. Releasing it
	// between them lets a concurrent save interleave: an issuance snapshot
	// written after a revocation resurrects revoked tokens in tokens.json,
	// and they become valid again after a restart.
	m.mu.Lock()
	defer m.mu.Unlock()
	payload := map[string]any{"_proxyUserId": m.proxyUserID}
	for token, info := range m.tokens {
		payload[token] = info
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(m.tokenFile, encoded, PrivateFileMode())
}

func (m *AuthManager) Authenticate(username, password string) (map[string]any, bool, error) {
	cfg := m.configStore.Snapshot()
	if username != cfg.Admin.Username {
		// Spend the same scrypt time a real check would, so the response does not confirm
		// which account name the administrator uses.
		spendVerifyTime(password)
		return nil, false, nil
	}
	if !VerifyPassword(password, cfg.Admin.Password) {
		return nil, false, nil
	}
	token := randomHex(16)
	m.mu.Lock()
	m.tokens[token] = tokenInfo{UserID: m.proxyUserID, Username: username, Role: "admin", CreatedAt: time.Now().UnixMilli(), AdminCredentialHash: adminCredentialFingerprint(cfg.Admin.Password)}
	m.mu.Unlock()
	if err := m.save(); err != nil {
		return nil, false, err
	}
	response := map[string]any{
		"User":        m.BuildUserObject(),
		"AccessToken": token,
		"ServerId":    cfg.Server.ID,
		"SessionInfo": map[string]any{
			"UserId":                m.proxyUserID,
			"UserName":              username,
			"ServerId":              cfg.Server.ID,
			"Id":                    randomHex(16),
			"DeviceId":              "proxy",
			"DeviceName":            "Proxy Session",
			"Client":                "Emby-In-One",
			"ApplicationVersion":    "1.0.0",
			"SupportsRemoteControl": false,
			"PlayableMediaTypes":    []string{"Audio", "Video"},
			"SupportedCommands":     []any{},
		},
	}
	return response, true, nil
}

// UserTokenCredentialCurrent reports whether a local-user token is still bound
// to the user's persisted credential generation. The generation is stored in the
// users table and bumped in the same SQLite transaction as a password change or
// an enable/disable flip, so a stale token is refused on the very next request
// and stays refused after a restart, even when the tokens.json revocation could
// not be written.
//
// Tokens from before the binding existed carry no generation. They are migrated
// once, here, and only while the account is still at generation 0 (no credential
// change since the upgrade): a legacy token cannot prove it postdates a change,
// so it must not be laundered into the current generation. The migrated binding
// is persisted to tokens.json before the token is trusted; if that write fails
// the token is refused (fail closed) and a later request retries the migration.
func (m *AuthManager) UserTokenCredentialCurrent(token string, info *tokenInfo, users *UserStore) bool {
	if info == nil || users == nil || info.Role != "user" {
		return false
	}
	current, ok := users.CredentialVersionOf(info.UserID)
	if !ok {
		return false
	}
	if info.CredentialVersion != nil {
		return current == *info.CredentialVersion
	}
	return m.bindLegacyTokenCredentialVersion(token, info.UserID, users, current)
}

// bindLegacyTokenCredentialVersion performs the one-time migration described on
// UserTokenCredentialCurrent. current is the account's generation read by the
// caller.
func (m *AuthManager) bindLegacyTokenCredentialVersion(token, userID string, users *UserStore, current int64) bool {
	m.legacyTokenMu.Lock()
	defer m.legacyTokenMu.Unlock()

	m.mu.RLock()
	stored, present := m.tokens[token]
	m.mu.RUnlock()
	if !present {
		return false
	}
	if stored.CredentialVersion != nil {
		// A concurrent request finished the migration first.
		return current == *stored.CredentialVersion
	}
	if current != 0 {
		m.noteLegacyMigrationLocked(token, "warn", fmt.Sprintf("Refusing a pre-credential-generation token of user %s: the account already has credential generation %d, so the token cannot be proven current", userID, current))
		return false
	}
	binding := current
	stored.CredentialVersion = &binding
	m.mu.Lock()
	m.tokens[token] = stored
	m.mu.Unlock()
	if err := m.save(); err != nil {
		// Fail closed: undo the in-memory binding so every request keeps refusing
		// the token until the file write succeeds, and do not report success when
		// a restart would read the unbound form again.
		m.mu.Lock()
		if rolledBack, present := m.tokens[token]; present && rolledBack.CredentialVersion != nil && *rolledBack.CredentialVersion == binding {
			rolledBack.CredentialVersion = nil
			m.tokens[token] = rolledBack
		}
		m.mu.Unlock()
		m.noteLegacyMigrationLocked(token, "error", fmt.Sprintf("Legacy proxy token migration for user %s could not be persisted; refusing the token (fail closed): %s", userID, err))
		return false
	}
	// The account may have changed while the migration was being written; the
	// binding is only trusted if it still names the live generation.
	if latest, ok := users.CredentialVersionOf(userID); !ok || latest != binding {
		return false
	}
	m.noteLegacyMigrationLocked(token, "info", fmt.Sprintf("Bound a legacy proxy token of user %s to persisted credential generation %d", userID, binding))
	return true
}

// noteLegacyMigrationLocked logs a migration outcome once per token. The caller
// holds legacyTokenMu and passes a logger level name. The token value itself is
// never logged.
func (m *AuthManager) noteLegacyMigrationLocked(token, level, message string) {
	if m.legacyMigrationNotices == nil {
		m.legacyMigrationNotices = make(map[string]struct{})
	}
	if _, seen := m.legacyMigrationNotices[token]; seen {
		return
	}
	m.legacyMigrationNotices[token] = struct{}{}
	if m.logger == nil {
		return
	}
	switch level {
	case "error":
		m.logger.Errorf("%s", message)
	case "warn":
		m.logger.Warnf("%s", message)
	default:
		m.logger.Infof("%s", message)
	}
}

// HasIssuedToken reports whether token is a proxy token this manager issued.
// It is a membership question, so it does not run ValidateToken's logging or
// return the token's owner.
func (m *AuthManager) HasIssuedToken(value string) bool {
	if value == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.tokens[value]
	return ok
}

// UserIDForToken returns the user a proxy token belongs to, without the logging
// side effects of ValidateToken.
func (m *AuthManager) UserIDForToken(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	info, ok := m.tokens[value]
	if !ok {
		return "", false
	}
	return info.UserID, true
}

// ValidateToken returns the proxy token's owner, or nil when the token is
// unknown or no longer matches the credential it was issued against. The
// generation of a local user account is checked by UserTokenCredentialCurrent
// (it needs the UserStore); the administrator's own credential binding is
// checked here because it lives in the ConfigStore.
func (m *AuthManager) ValidateToken(token string) *tokenInfo {
	if token == "" {
		return nil
	}
	m.mu.RLock()
	info, ok := m.tokens[token]
	knownTokens := len(m.tokens)
	m.mu.RUnlock()
	if !ok {
		// Never log any prefix of the presented token: a brute-forcer who guesses the
		// first 32 bits would otherwise get log confirmation and a shortened search
		// space. The count of known tokens is enough to spot a reload problem.
		if m.logger != nil {
			m.logger.Debugf("Token rejected (not found), known tokens=%d", knownTokens)
		}
		return nil
	}
	infoCopy := info
	// An administrator password change is committed to config.yaml before the
	// token revocation runs. When that revocation could not be persisted the old
	// token is still in tokens.json, so bind each admin token to the credential
	// it was issued against and reject it here: the check is derived from the
	// live config and therefore also holds after a restart. An empty fingerprint
	// never matches (fail closed for a token we could not bind).
	if infoCopy.Role == "admin" {
		cfg := m.configStore.Snapshot()
		if infoCopy.AdminCredentialHash == "" || adminCredentialFingerprint(cfg.Admin.Password) != infoCopy.AdminCredentialHash {
			if m.logger != nil {
				m.logger.Debugf("Token rejected (admin credential changed)")
			}
			return nil
		}
	}
	return &infoCopy
}

// RevokeToken removes one token and reports whether it existed and whether the
// removal was persisted. A caller must not report a successful logout when the
// removal could not be written: the token is put back so memory matches the file
// a restart would read.
func (m *AuthManager) RevokeToken(token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	m.mu.Lock()
	info, ok := m.tokens[token]
	if ok {
		delete(m.tokens, token)
	}
	m.mu.Unlock()
	if !ok {
		return false, nil
	}
	if m.identity != nil {
		m.identity.DeleteCaptured(token)
	}
	if err := m.save(); err != nil {
		if m.logger != nil {
			m.logger.Errorf("revoke token: persisting tokens.json failed, keeping the token: %s", err)
		}
		// A revocation we could not persist must not be reported as done: put
		// the token back so memory matches the file the next restart reads.
		m.mu.Lock()
		m.tokens[token] = info
		m.mu.Unlock()
		return false, err
	}
	return true, nil
}

// RevokeAllTokens removes all proxy tokens and their associated captured identity data.
// Used when admin password is changed or reset via CLI. It returns the persistence
// error for the same reason RevokeToken does: the caller must not claim the
// sessions are gone when a restart would restore them.
func (m *AuthManager) RevokeAllTokens() error {
	m.mu.Lock()
	old := m.tokens
	m.tokens = make(map[string]tokenInfo)
	m.mu.Unlock()
	for token := range old {
		if m.identity != nil {
			m.identity.DeleteCaptured(token)
		}
	}
	if err := m.save(); err != nil {
		if m.logger != nil {
			m.logger.Errorf("revoke all tokens: persisting tokens.json failed: %s", err)
		}
		// Restore the in-memory set so it does not diverge from the file; the
		// old tokens stay valid (matching disk) until a later save succeeds.
		m.mu.Lock()
		for token, info := range old {
			m.tokens[token] = info
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

// AuthenticateUser generates a token for an already-verified user from UserStore.
func (m *AuthManager) AuthenticateUser(user *User) (map[string]any, string, error) {
	token := randomHex(16)
	credentialVersion := user.CredentialVersion
	m.mu.Lock()
	m.tokens[token] = tokenInfo{
		UserID:            user.ID,
		Username:          user.Username,
		Role:              "user",
		AllowedServers:    append([]string(nil), user.AllowedServers...),
		CreatedAt:         time.Now().UnixMilli(),
		CredentialVersion: &credentialVersion,
	}
	m.mu.Unlock()
	if err := m.save(); err != nil {
		return nil, "", err
	}
	cfg := m.configStore.Snapshot()
	response := map[string]any{
		"User":        m.BuildUserObjectForUser(user),
		"AccessToken": token,
		"ServerId":    cfg.Server.ID,
		"SessionInfo": map[string]any{
			"UserId":                user.ID,
			"UserName":              user.Username,
			"ServerId":              cfg.Server.ID,
			"Id":                    randomHex(16),
			"DeviceId":              "proxy",
			"DeviceName":            "Proxy Session",
			"Client":                "Emby-In-One",
			"ApplicationVersion":    "1.0.0",
			"SupportsRemoteControl": false,
			"PlayableMediaTypes":    []string{"Audio", "Video"},
			"SupportedCommands":     []any{},
		},
	}
	return response, token, nil
}

// BuildUserObjectForUser returns an Emby-compatible User object for a regular user.
func (m *AuthManager) BuildUserObjectForUser(user *User) map[string]any {
	cfg := m.configStore.Snapshot()
	return map[string]any{
		"Name":                      user.Username,
		"ServerId":                  cfg.Server.ID,
		"Id":                        user.ID,
		"HasPassword":               true,
		"HasConfiguredPassword":     true,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": map[string]any{
			"IsAdministrator":                false,
			"IsHidden":                       false,
			"IsDisabled":                     false,
			"EnableUserPreferenceAccess":     true,
			"EnableContentDownloading":       true,
			"EnableRemoteAccess":             true,
			"EnableLiveTvAccess":             true,
			"EnableLiveTvManagement":         false,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": true,
			"EnableVideoPlaybackTranscoding": true,
			"EnablePlaybackRemuxing":         true,
			"EnableContentDeletion":          false,
			"EnableSyncTranscoding":          true,
			"EnableMediaConversion":          true,
			"EnableAllDevices":               true,
			"EnableAllChannels":              true,
			"EnableAllFolders":               true,
			"EnablePublicSharing":            true,
			"InvalidLoginAttemptCount":       0,
			"RemoteClientBitrateLimit":       0,
		},
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack":      true,
			"DisplayMissingEpisodes":     false,
			"EnableLocalPassword":        false,
			"HidePlayedInLatest":         true,
			"RememberAudioSelections":    true,
			"RememberSubtitleSelections": true,
			"EnableNextEpisodeAutoPlay":  true,
		},
	}
}

// RevokeTokensByUserID removes all tokens belonging to a specific user. It
// returns the persistence error (and restores the tokens) when the removal could
// not be written, so the caller cannot report a session invalidation that a
// restart would undo.
func (m *AuthManager) RevokeTokensByUserID(userID string) error {
	m.mu.Lock()
	removed := make(map[string]tokenInfo)
	for token, info := range m.tokens {
		if info.UserID == userID {
			removed[token] = info
			delete(m.tokens, token)
			if m.identity != nil {
				m.identity.DeleteCaptured(token)
			}
		}
	}
	m.mu.Unlock()
	if len(removed) == 0 {
		return nil
	}
	if err := m.save(); err != nil {
		if m.logger != nil {
			m.logger.Errorf("revoke tokens for user %s: persisting tokens.json failed: %s", userID, err)
		}
		// Put the tokens back so memory matches the file; the caller (disable or
		// delete a user) must not believe a revocation landed when it did not.
		m.mu.Lock()
		for token, info := range removed {
			m.tokens[token] = info
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *AuthManager) ProxyUserID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.proxyUserID
}

// clientFacingUserID is the user ID EIO reports back to a client for the current
// request. An authenticated proxy user sees its own ID; only public or internal
// paths with no proxy user fall back to the global admin placeholder.
func (a *App) clientFacingUserID(reqCtx *RequestContext) string {
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.UserID != "" {
		return reqCtx.ProxyUser.UserID
	}
	if a.Auth == nil {
		return ""
	}
	return a.Auth.ProxyUserID()
}

func (m *AuthManager) BuildUserObject() map[string]any {
	cfg := m.configStore.Snapshot()
	return map[string]any{
		"Name":                      cfg.Admin.Username,
		"ServerId":                  cfg.Server.ID,
		"Id":                        m.ProxyUserID(),
		"HasPassword":               true,
		"HasConfiguredPassword":     true,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": map[string]any{
			"IsAdministrator":                true,
			"IsHidden":                       false,
			"IsDisabled":                     false,
			"EnableUserPreferenceAccess":     true,
			"EnableContentDownloading":       true,
			"EnableRemoteAccess":             true,
			"EnableLiveTvAccess":             true,
			"EnableLiveTvManagement":         true,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": true,
			"EnableVideoPlaybackTranscoding": true,
			"EnablePlaybackRemuxing":         true,
			"EnableContentDeletion":          false,
			"EnableSyncTranscoding":          true,
			"EnableMediaConversion":          true,
			"EnableAllDevices":               true,
			"EnableAllChannels":              true,
			"EnableAllFolders":               true,
			"EnablePublicSharing":            true,
			"InvalidLoginAttemptCount":       0,
			"RemoteClientBitrateLimit":       0,
		},
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack":      true,
			"DisplayMissingEpisodes":     false,
			"EnableLocalPassword":        false,
			"HidePlayedInLatest":         true,
			"RememberAudioSelections":    true,
			"RememberSubtitleSelections": true,
			"EnableNextEpisodeAutoPlay":  true,
		},
	}
}
