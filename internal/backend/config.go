package backend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type Config struct {
	Path     string
	DataDir  string
	Server   ServerConfig
	Admin    AdminConfig
	Playback PlaybackConfig
	Logging  LoggingConfig
	Timeouts TimeoutsConfig
	Proxies  []ProxyConfig
	Upstream []UpstreamConfig
	// dataDirSetting is dataDir as written in the file, or empty when the file
	// leaves it out. DataDir always holds the directory in use.
	dataDirSetting  string
	proxyImagesSet  bool
	loggingLevelSet bool
}

type LoggingConfig struct {
	Level string
}

type ServerConfig struct {
	Port            int
	Name            string
	ID              string
	TrustProxy      bool
	ResourceProfile string
	// ResourceHintDismissed records that an administrator chose a profile, so
	// the panel stops recommending the low one on small machines.
	ResourceHintDismissed bool
}

type AdminConfig struct {
	Username string
	Password string
}

type PlaybackConfig struct {
	Mode string
	// ProxyImages keeps image requests on this server when direct playback is
	// selected. The zero value preserves the historical default for old configs.
	ProxyImages bool
	// DualCacheEnabled turns on the strict dual-cache admission path for the
	// web player (300,000,000-byte / 120-second forward budget). The zero
	// value keeps the default baseline playback, so old configs keep working.
	DualCacheEnabled bool
	// WatchPartyEnabled turns on the process-local watch party MVP ("一起看").
	// The zero value keeps it off: old configs expose no room entry and no
	// watch route answers. It is independent of every playback mode.
	WatchPartyEnabled bool
}

type TimeoutsConfig struct {
	API                 int
	Global              int
	Login               int
	HealthCheck         int
	HealthInterval      int
	RetryJitterPercent  int
	SearchGracePeriod   int // 搜索、列表与播放信息的聚合宽恕期 (ms)，默认 3000，0=等待全部服务器
	MetadataGracePeriod int // 条目详情多副本获取宽恕期 (ms)，默认 3000，0=等待全部服务器
	LatestGracePeriod   int // 最新添加宽恕期 (ms)，默认 0=等待全部服务器
	// 中文：streamIdle 是单个上游媒体 Read 的空闲上限，默认 0=关闭。
	// StreamIdle bounds one blocking upstream media Read. 0 (the default) keeps
	// the previous behavior: no per-read watchdog. The admin panel surface is
	// intentionally not wired yet; the value comes from the config file.
	StreamIdle int // 媒体上游读取空闲超时 (ms)，0=关闭
}

type ProxyConfig struct {
	ID   string
	Name string
	URL  string
}

type UpstreamConfig struct {
	ID           string
	Name         string
	URL          string
	Username     string
	Password     string
	APIKey       string
	PlaybackMode string
	// ProxyImages overrides playback.proxyImages for this upstream. Nil inherits
	// the global value, while an explicit false keeps image handoff enabled.
	ProxyImages      *bool
	SpoofClient      string
	UAProfileID      string
	FollowRedirects  bool
	ProxyID          string
	PriorityMetadata bool
	// AggregationDisabled keeps the server configured, online-checked and
	// manageable but excludes it from content aggregation. The zero value means
	// aggregation is enabled, so an old config without the key keeps working.
	AggregationDisabled bool
	StreamingURL        string   // first entry of StreamingURLs; kept as the single-value view
	StreamingURLs       []string // ordered stream bases: [0] primary, [1:] fallbacks
	CustomUserAgent     string
	CustomClient        string
	CustomClientVersion string
	CustomDeviceName    string
	CustomDeviceId      string
	MaxConcurrent       int
	// PagedScan opts this upstream into the narrow-window paged scan. Most Emby
	// servers accept a single Limit=5000 item query; a modified deployment refuses
	// any window above 200 with a bare 400, so those need one marked here.
	PagedScan bool

	// These fields exist only while parsing legacy YAML and are cleared before
	// the parsed config is returned.
	legacyDirectRedirect bool
	playbackModeSet      bool
}

type ConfigStore struct {
	mu                 sync.RWMutex
	config             *Config
	adminFingerprint   string
	catalogFingerprint string
}

func DetectConfigPath() string {
	candidates := []string{
		"/app/config/config.yaml",
		filepath.Join("config", "config.yaml"),
		"config.yaml",
		filepath.Join("..", "config", "config.yaml"),
		filepath.Join("..", "config.yaml"),
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return filepath.Join("config", "config.yaml")
}

func LoadConfigStore() (*ConfigStore, error) {
	return loadConfigStore(DetectConfigPath())
}

func loadConfigStore(path string) (*ConfigStore, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := parseConfigYAML(string(raw))
	if err != nil {
		return nil, err
	}
	cfg.Path = path
	switch cfg.Server.ResourceProfile {
	case "":
		cfg.Server.ResourceProfile = standardProfile
	case standardProfile, lowProfile:
	default:
		return nil, fmt.Errorf("server.resourceProfile must be standard or low")
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8096
	}
	if cfg.Server.Name == "" {
		cfg.Server.Name = "Emby In One"
	}
	dirty := false
	if cfg.Server.ID == "" {
		cfg.Server.ID = randomHex(16)
		dirty = true
	}
	if cfg.Playback.Mode == "" {
		cfg.Playback.Mode = "proxy"
	}
	if cfg.Logging.Level == "" {
		cfg.Logging.Level = "info"
	}
	if err := validateLogLevel(cfg.Logging.Level); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if !cfg.proxyImagesSet {
		cfg.Playback.ProxyImages = true
	}
	if cfg.Timeouts.API == 0 {
		cfg.Timeouts.API = 30000
	}
	if cfg.Timeouts.Global == 0 {
		cfg.Timeouts.Global = 15000
	}
	// 30000 keeps the login as forgiving as it was before the setting was wired up:
	// every request used to inherit timeouts.API.
	if cfg.Timeouts.Login == 0 {
		cfg.Timeouts.Login = 30000
	}
	// 30000 keeps the health check as forgiving as it was before the setting was
	// wired up: every request used to inherit timeouts.API.
	if cfg.Timeouts.HealthCheck == 0 {
		cfg.Timeouts.HealthCheck = 30000
	}
	if cfg.Timeouts.HealthInterval == 0 {
		cfg.Timeouts.HealthInterval = 60000
	}
	// The grace periods get their defaults in parseConfigYAML: an explicit 0 means
	// "wait for every server" and must survive a restart.
	if err := validateTimeouts(cfg.Timeouts); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if cfg.Admin.Username == "" || cfg.Admin.Password == "" {
		return nil, errors.New("config: admin.username and admin.password are required")
	}
	seenIDs := make(map[string]bool)
	for i := range cfg.Upstream {
		u := &cfg.Upstream[i]
		if u.ID == "" || seenIDs[u.ID] {
			dirty = true
			u.ID = ""
		}
		normalizeUpstream(u, i, cfg)
		seenIDs[u.ID] = true
	}
	if cfg.DataDir == "" {
		cfg.DataDir = defaultDataDir()
	}
	store := &ConfigStore{config: cfg, adminFingerprint: adminCredentialFingerprint(cfg.Admin.Password)}
	if dirty {
		// The normalized config minted IDs (server.id / upstream ids) the
		// persistent data is keyed by. Running with them while the file still
		// holds the old bytes would drift again on the next restart, orphaning
		// mappings and watch history, so a failed write is a startup error.
		if err := store.Save(); err != nil {
			return nil, fmt.Errorf("config: persist generated ids: %w", err)
		}
	}
	return store, nil
}

func normalizeUpstream(upstream *UpstreamConfig, index int, cfg *Config) {
	if upstream.ID == "" {
		taken := make(map[string]bool)
		for i, u := range cfg.Upstream {
			if i != index && u.ID != "" {
				taken[u.ID] = true
			}
		}
		for {
			id := randomHex(8)
			if !taken[id] {
				upstream.ID = id
				break
			}
		}
	}
	upstream.URL = strings.TrimRight(upstream.URL, "/")
	normalizeStreamingURLs(upstream)
	if upstream.Name == "" {
		upstream.Name = fmt.Sprintf("Server %d", index+1)
	}
	if upstream.SpoofClient == "" {
		upstream.SpoofClient = "passthrough"
	}
	migrateLegacyOfficialIdentity(upstream, cfg.Server.ID)
	// The built-in "none" and "infuse" profiles no longer exist. Both migrate
	// to passthrough, which waits for a real client identity instead of
	// sending a fabricated one; any other unknown value coerces the same way
	// so no request can ever leave this proxy with an invented client profile.
	// "resident" is a first-class mode: a server bound to a saved resident
	// identity. passthrough and custom stay as they were. Any other unknown
	// value coerces to passthrough so no request can leave with an invented
	// client profile.
	switch upstream.SpoofClient {
	case "passthrough", "custom", "resident":
	default:
		upstream.SpoofClient = "passthrough"
	}
	// Only resident mode carries a resident profile reference.
	if upstream.SpoofClient != "resident" {
		upstream.UAProfileID = ""
	}
}

// normalizeStreamingURLs canonicalizes the ordered stream-base list: trims and
// drops empties, folds the legacy single streamingUrl key in, removes
// duplicates, and keeps StreamingURL pointing at the first entry (or "" when
// the list is empty, which means "same as the API address").
func normalizeStreamingURLs(upstream *UpstreamConfig) {
	merged := make([]string, 0, len(upstream.StreamingURLs)+1)
	merged = append(merged, upstream.StreamingURLs...)
	if upstream.StreamingURL != "" {
		merged = append(merged, upstream.StreamingURL)
	}
	seen := make(map[string]bool, len(merged))
	upstream.StreamingURLs = upstream.StreamingURLs[:0]
	for _, raw := range merged {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		upstream.StreamingURLs = append(upstream.StreamingURLs, trimmed)
	}
	if len(upstream.StreamingURLs) > 0 {
		upstream.StreamingURL = upstream.StreamingURLs[0]
	} else {
		upstream.StreamingURL = ""
	}
}

func (s *ConfigStore) Snapshot() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(*s.config)
}

func (s *ConfigStore) adminCredentialFingerprint() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.adminFingerprint == "" {
		return adminCredentialFingerprint(s.config.Admin.Password)
	}
	return s.adminFingerprint
}

func (s *ConfigStore) catalogSnapshotFingerprint() (string, error) {
	s.mu.RLock()
	digest := s.catalogFingerprint
	s.mu.RUnlock()
	if digest != "" {
		return digest, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalogFingerprint == "" {
		var err error
		s.catalogFingerprint, err = catalogSnapshotJSONFingerprint(cloneConfig(*s.config))
		if err != nil {
			return "", err
		}
	}
	return s.catalogFingerprint, nil
}

func (s *ConfigStore) Mutate(fn func(cfg *Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := fn(s.config)
	s.refreshFingerprintsLocked()
	return err
}

func (s *ConfigStore) Replace(cfg Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clone := cloneConfig(cfg)
	s.config = &clone
	s.refreshFingerprintsLocked()
}

// SaveAndReplace renders the candidate config and writes it atomically under the
// store lock, then publishes it as the in-memory config only after the write
// succeeds. A failed write leaves the previous config untouched.
func (s *ConfigStore) SaveAndReplace(next Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	clone := cloneConfig(next)
	path := clone.Path
	if strings.TrimSpace(path) == "" {
		path = s.config.Path
	}
	clone.Path = path
	if strings.TrimSpace(path) != "" {
		content := renderConfigYAML(&clone)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := WriteFileAtomic(path, []byte(content), 0o600); err != nil {
			return err
		}
	}
	s.config = &clone
	s.refreshFingerprintsLocked()
	return nil
}

func (s *ConfigStore) refreshFingerprintsLocked() {
	s.adminFingerprint = adminCredentialFingerprint(s.config.Admin.Password)
	s.catalogFingerprint = ""
}

// cloneConfig deep-copies the slices a caller could otherwise share with the
// store's live config.
func cloneConfig(cfg Config) Config {
	clone := cfg
	clone.Proxies = append([]ProxyConfig(nil), cfg.Proxies...)
	clone.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	for i := range clone.Upstream {
		clone.Upstream[i].StreamingURLs = append([]string(nil), cfg.Upstream[i].StreamingURLs...)
		if cfg.Upstream[i].ProxyImages != nil {
			proxyImages := *cfg.Upstream[i].ProxyImages
			clone.Upstream[i].ProxyImages = &proxyImages
		}
	}
	return clone
}

// effectiveProxyImages resolves an upstream override against the global
// playback setting. A nil override preserves the long-standing global default.
func effectiveProxyImages(global bool, override *bool) bool {
	if override != nil {
		return *override
	}
	return global
}

func upstreamProxyImagesMode(override *bool) string {
	if override == nil {
		return "inherit"
	}
	if *override {
		return "proxy"
	}
	return "direct"
}

// Save renders the current config and writes it atomically. The lock is held
// across both steps: rendering under RLock and writing it afterwards let two
// concurrent saves interleave their writes, so an older render could
// overwrite a newer one and silently drop the mutations the newer render
// already contained.
func (s *ConfigStore) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	content := renderConfigYAML(s.config)
	path := s.config.Path
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return WriteFileAtomic(path, []byte(content), 0o600)
}

func parseConfigYAML(raw string) (*Config, error) {
	cfg := &Config{Timeouts: TimeoutsConfig{
		RetryJitterPercent:  defaultRetryJitterPercent,
		SearchGracePeriod:   defaultGraceMillis,
		MetadataGracePeriod: defaultGraceMillis,
	}, Proxies: []ProxyConfig{}, Upstream: []UpstreamConfig{}}
	section := ""
	inList := false
	listName := ""
	currentIndex := -1

	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for _, line := range lines {
		line = stripYAMLComment(line)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))

		if indent == 0 {
			inList = false
			currentIndex = -1
			listName = ""
			parts := strings.SplitN(trimmed, ":", 2)
			key := strings.TrimSpace(parts[0])
			val := ""
			if len(parts) > 1 {
				val = strings.TrimSpace(parts[1])
			}
			switch key {
			case "server", "admin", "playback", "logging", "timeouts":
				section = key
			case "proxies", "upstream":
				section = key
				if val == "[]" || val == "" {
					continue
				}
			case "dataDir":
				cfg.DataDir = parseStringValue(val)
				cfg.dataDirSetting = cfg.DataDir
			}
			continue
		}

		if (section == "proxies" || section == "upstream") && indent == 2 && strings.HasPrefix(trimmed, "-") {
			inList = true
			listName = section
			currentIndex++
			if listName == "proxies" {
				cfg.Proxies = append(cfg.Proxies, ProxyConfig{})
			} else {
				cfg.Upstream = append(cfg.Upstream, UpstreamConfig{FollowRedirects: true})
			}
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			if trimmed != "" {
				key, value := parseKeyValue(trimmed)
				if err := assignListField(cfg, listName, currentIndex, key, value); err != nil {
					return nil, err
				}
			}
			continue
		}

		key, value := parseKeyValue(trimmed)
		if inList && currentIndex >= 0 {
			if err := assignListField(cfg, listName, currentIndex, key, value); err != nil {
				return nil, err
			}
			continue
		}
		if err := assignSectionField(cfg, section, key, value); err != nil {
			return nil, err
		}
	}
	for i := range cfg.Upstream {
		upstream := &cfg.Upstream[i]
		if upstream.legacyDirectRedirect && !upstream.playbackModeSet {
			upstream.PlaybackMode = "redirect"
		}
		upstream.legacyDirectRedirect = false
		upstream.playbackModeSet = false
	}
	return cfg, nil
}

// stripYAMLComment removes a trailing # comment while respecting quoted strings.
func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	for i, ch := range line {
		switch ch {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble {
				return line[:i]
			}
		}
	}
	return line
}

func parseKeyValue(line string) (string, string) {
	parts := strings.SplitN(line, ":", 2)
	key := strings.TrimSpace(parts[0])
	value := ""
	if len(parts) > 1 {
		value = strings.TrimSpace(parts[1])
	}
	return key, value
}

// parseStringValue unquotes a scalar the way renderConfigYAML writes it. Only a
// matching pair of outer quotes is removed, so a value that legitimately starts or
// ends with a quote survives a save/load cycle.
func parseStringValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "null" {
		return ""
	}
	if len(value) < 2 || value[0] != value[len(value)-1] || (value[0] != '\'' && value[0] != '"') {
		return value
	}
	inner := value[1 : len(value)-1]
	if value[0] == '\'' {
		// yamlStr escapes a single quote inside a scalar by doubling it.
		return strings.ReplaceAll(inner, "''", "'")
	}
	return inner
}

func parseBoolValue(value string) bool {
	value = strings.ToLower(parseStringValue(value))
	return value == "true" || value == "yes" || value == "1"
}

func parseProxyImagesValue(value string) (bool, error) {
	switch strings.ToLower(parseStringValue(value)) {
	case "true", "yes", "1", "on":
		return true, nil
	case "false", "no", "0", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", value)
	}
}

// parseStringListValue parses a YAML flow sequence of scalars, e.g.
// ["https://a", 'https://b']. It exists because the config parser is line
// based and cannot read a block list nested inside an upstream entry; a flow
// sequence is a single line and survives it. A bare scalar (no brackets)
// yields a one-element list so hand-edited files can write either shape.
func parseStringListValue(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return []string{parseStringValue(value)}
	}
	inner := strings.TrimSpace(value[1 : len(value)-1])
	if inner == "" {
		return nil
	}
	items := strings.Split(inner, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		out = append(out, parseStringValue(item))
	}
	return out
}

func parseIntValue(value string) int {
	n, _ := strconv.Atoi(parseStringValue(value))
	return n
}

// defaultGraceMillis applies when a grace period is missing, blank or not a number.
const defaultGraceMillis = 3000

func parseGraceValue(value string) int {
	n, err := strconv.Atoi(parseStringValue(value))
	if err != nil {
		return defaultGraceMillis
	}
	return n
}

func assignSectionField(cfg *Config, section, key, value string) error {
	switch section {
	case "server":
		switch key {
		case "port":
			cfg.Server.Port = parseIntValue(value)
		case "name":
			cfg.Server.Name = parseStringValue(value)
		case "id":
			cfg.Server.ID = parseStringValue(value)
		case "resourceProfile":
			cfg.Server.ResourceProfile = parseStringValue(value)
		case "resourceHintDismissed":
			cfg.Server.ResourceHintDismissed = parseBoolValue(value)
		case "trustProxy":
			cfg.Server.TrustProxy = parseBoolValue(value)
		}
	case "admin":
		switch key {
		case "username":
			cfg.Admin.Username = parseStringValue(value)
		case "password":
			cfg.Admin.Password = parseStringValue(value)
		}
	case "playback":
		switch key {
		case "mode":
			cfg.Playback.Mode = parseStringValue(value)
		case "proxyImages":
			proxyImages, err := parseProxyImagesValue(value)
			if err != nil {
				return fmt.Errorf("playback.proxyImages: %w", err)
			}
			cfg.Playback.ProxyImages = proxyImages
			cfg.proxyImagesSet = true
		case "dualCache":
			cfg.Playback.DualCacheEnabled = parseBoolValue(value)
		case "watchParty":
			cfg.Playback.WatchPartyEnabled = parseBoolValue(value)
		}
	case "logging":
		if key == "level" {
			cfg.Logging.Level = strings.ToLower(strings.TrimSpace(parseStringValue(value)))
			cfg.loggingLevelSet = true
		}
	case "timeouts":
		switch key {
		case "api":
			cfg.Timeouts.API = parseIntValue(value)
		case "global":
			cfg.Timeouts.Global = parseIntValue(value)
		case "login":
			cfg.Timeouts.Login = parseIntValue(value)
		case "healthCheck":
			cfg.Timeouts.HealthCheck = parseIntValue(value)
		case "retryJitterPercent":
			n, err := strconv.Atoi(parseStringValue(value))
			if err != nil {
				n = -1
			}
			cfg.Timeouts.RetryJitterPercent = n
		case "healthInterval":
			cfg.Timeouts.HealthInterval = parseIntValue(value)
		case "searchGracePeriod":
			cfg.Timeouts.SearchGracePeriod = parseGraceValue(value)
		case "metadataGracePeriod":
			cfg.Timeouts.MetadataGracePeriod = parseGraceValue(value)
		case "latestGracePeriod":
			cfg.Timeouts.LatestGracePeriod = parseIntValue(value)
		case "streamIdle":
			cfg.Timeouts.StreamIdle = parseIntValue(value)
		}
	}
	return nil
}

func validateLogLevel(level string) error {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "error", "warn", "info", "debug":
		return nil
	default:
		return fmt.Errorf("logging.level must be off, error, warn, info, or debug")
	}
}

func assignListField(cfg *Config, listName string, index int, key, value string) error {
	switch listName {
	case "proxies":
		proxy := &cfg.Proxies[index]
		switch key {
		case "id":
			proxy.ID = parseStringValue(value)
		case "name":
			proxy.Name = parseStringValue(value)
		case "url":
			proxy.URL = parseStringValue(value)
		}
	case "upstream":
		upstream := &cfg.Upstream[index]
		switch key {
		case "id":
			upstream.ID = parseStringValue(value)
		case "name":
			upstream.Name = parseStringValue(value)
		case "url":
			upstream.URL = parseStringValue(value)
		case "username":
			upstream.Username = parseStringValue(value)
		case "password":
			upstream.Password = parseStringValue(value)
		case "apiKey":
			upstream.APIKey = parseStringValue(value)
		case "playbackMode":
			upstream.PlaybackMode = parseStringValue(value)
			upstream.playbackModeSet = true
		case "proxyImages":
			switch strings.TrimSpace(value) {
			case "", "~", "null", "Null", "NULL":
				upstream.ProxyImages = nil
			default:
				proxyImages, err := parseProxyImagesValue(value)
				if err != nil {
					return fmt.Errorf("upstream[%d].proxyImages: %w", index, err)
				}
				upstream.ProxyImages = &proxyImages
			}
		case "spoofClient":
			upstream.SpoofClient = parseStringValue(value)
		case "uaProfileId":
			upstream.UAProfileID = parseStringValue(value)
		case "followRedirects":
			upstream.FollowRedirects = parseBoolValue(value)
		case "proxyId":
			upstream.ProxyID = parseStringValue(value)
		case "priorityMetadata":
			upstream.PriorityMetadata = parseBoolValue(value)
		case "aggregationDisabled":
			upstream.AggregationDisabled = parseBoolValue(value)
		case "streamingUrl":
			upstream.StreamingURL = parseStringValue(value)
		case "streamingUrls":
			upstream.StreamingURLs = append(upstream.StreamingURLs, parseStringListValue(value)...)
		case "customUserAgent":
			upstream.CustomUserAgent = parseStringValue(value)
		case "customClient":
			upstream.CustomClient = parseStringValue(value)
		case "customClientVersion":
			upstream.CustomClientVersion = parseStringValue(value)
		case "customDeviceName":
			upstream.CustomDeviceName = parseStringValue(value)
		case "customDeviceId":
			upstream.CustomDeviceId = parseStringValue(value)
		case "maxConcurrent":
			upstream.MaxConcurrent = parseIntValue(value)
		case "pagedScan":
			upstream.PagedScan = parseBoolValue(value)
		case "directRedirect":
			if parseBoolValue(value) {
				upstream.legacyDirectRedirect = true
			}
		}
	}
	return nil
}

func yamlStr(s string) string {
	// Use single-quoted YAML scalar; escape internal single quotes by doubling them.
	// Values containing newlines are not supported: the parser reads line by line.
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// joinQuoted renders a flow-sequence body: 'a', 'b'. Used only by
// renderConfigYAML for streamingUrls.
func joinQuoted(items []string) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, yamlStr(item))
	}
	return strings.Join(parts, ", ")
}

func renderConfigYAML(cfg *Config) string {
	var b strings.Builder
	if cfg.dataDirSetting != "" {
		fmt.Fprintf(&b, "dataDir: %s\n\n", yamlStr(cfg.dataDirSetting))
	}
	b.WriteString("server:\n")
	fmt.Fprintf(&b, "  port: %d\n", cfg.Server.Port)
	fmt.Fprintf(&b, "  name: %s\n", yamlStr(cfg.Server.Name))
	fmt.Fprintf(&b, "  id: %s\n", yamlStr(cfg.Server.ID))
	if cfg.Server.ResourceProfile != "" {
		fmt.Fprintf(&b, "  resourceProfile: %s\n", yamlStr(cfg.Server.ResourceProfile))
	}
	if cfg.Server.ResourceHintDismissed {
		b.WriteString("  resourceHintDismissed: true\n")
	}
	if cfg.Server.TrustProxy {
		b.WriteString("  trustProxy: true\n")
	}
	b.WriteString("\n")

	b.WriteString("admin:\n")
	fmt.Fprintf(&b, "  username: %s\n", yamlStr(cfg.Admin.Username))
	fmt.Fprintf(&b, "  password: %s\n\n", yamlStr(cfg.Admin.Password))

	b.WriteString("playback:\n")
	fmt.Fprintf(&b, "  mode: %s\n", yamlStr(cfg.Playback.Mode))
	fmt.Fprintf(&b, "  proxyImages: %t\n", cfg.Playback.ProxyImages)
	fmt.Fprintf(&b, "  dualCache: %t\n", cfg.Playback.DualCacheEnabled)
	fmt.Fprintf(&b, "  watchParty: %t\n\n", cfg.Playback.WatchPartyEnabled)
	b.WriteString("logging:\n")
	fmt.Fprintf(&b, "  level: %s\n\n", yamlStr(cfg.Logging.Level))

	b.WriteString("timeouts:\n")
	fmt.Fprintf(&b, "  api: %d\n", cfg.Timeouts.API)
	fmt.Fprintf(&b, "  global: %d\n", cfg.Timeouts.Global)
	fmt.Fprintf(&b, "  login: %d\n", cfg.Timeouts.Login)
	fmt.Fprintf(&b, "  healthCheck: %d\n", cfg.Timeouts.HealthCheck)
	fmt.Fprintf(&b, "  retryJitterPercent: %d\n", cfg.Timeouts.RetryJitterPercent)
	fmt.Fprintf(&b, "  healthInterval: %d\n", cfg.Timeouts.HealthInterval)
	fmt.Fprintf(&b, "  searchGracePeriod: %d\n", cfg.Timeouts.SearchGracePeriod)
	fmt.Fprintf(&b, "  metadataGracePeriod: %d\n", cfg.Timeouts.MetadataGracePeriod)
	fmt.Fprintf(&b, "  latestGracePeriod: %d\n", cfg.Timeouts.LatestGracePeriod)
	fmt.Fprintf(&b, "  streamIdle: %d\n\n", cfg.Timeouts.StreamIdle)

	if len(cfg.Proxies) == 0 {
		b.WriteString("proxies: []\n\n")
	} else {
		b.WriteString("proxies:\n")
		for _, proxy := range cfg.Proxies {
			fmt.Fprintf(&b, "  - id: %s\n", yamlStr(proxy.ID))
			fmt.Fprintf(&b, "    name: %s\n", yamlStr(proxy.Name))
			fmt.Fprintf(&b, "    url: %s\n", yamlStr(proxy.URL))
		}
		b.WriteString("\n")
	}

	if len(cfg.Upstream) == 0 {
		b.WriteString("upstream: []\n")
	} else {
		b.WriteString("upstream:\n")
		for _, upstream := range cfg.Upstream {
			if upstream.ID != "" {
				fmt.Fprintf(&b, "  - id: %s\n", yamlStr(upstream.ID))
				fmt.Fprintf(&b, "    name: %s\n", yamlStr(upstream.Name))
			} else {
				fmt.Fprintf(&b, "  - name: %s\n", yamlStr(upstream.Name))
			}
			fmt.Fprintf(&b, "    url: %s\n", yamlStr(upstream.URL))
			if upstream.AggregationDisabled {
				b.WriteString("    aggregationDisabled: true\n")
			}
			if upstream.APIKey != "" {
				fmt.Fprintf(&b, "    apiKey: %s\n", yamlStr(upstream.APIKey))
			} else {
				fmt.Fprintf(&b, "    username: %s\n", yamlStr(upstream.Username))
				fmt.Fprintf(&b, "    password: %s\n", yamlStr(upstream.Password))
			}
			if upstream.PlaybackMode != "" {
				fmt.Fprintf(&b, "    playbackMode: %s\n", yamlStr(upstream.PlaybackMode))
			}
			if upstream.ProxyImages != nil {
				fmt.Fprintf(&b, "    proxyImages: %t\n", *upstream.ProxyImages)
			}
			if upstream.SpoofClient != "" && upstream.SpoofClient != "passthrough" {
				fmt.Fprintf(&b, "    spoofClient: %s\n", yamlStr(upstream.SpoofClient))
			}
			if upstream.SpoofClient == "resident" && upstream.UAProfileID != "" {
				fmt.Fprintf(&b, "    uaProfileId: %s\n", yamlStr(upstream.UAProfileID))
			}
			if len(upstream.StreamingURLs) > 1 {
				fmt.Fprintf(&b, "    streamingUrls: [%s]\n", joinQuoted(upstream.StreamingURLs))
			} else if len(upstream.StreamingURLs) == 1 {
				fmt.Fprintf(&b, "    streamingUrl: %s\n", yamlStr(upstream.StreamingURLs[0]))
			}
			if upstream.SpoofClient == "custom" {
				if upstream.CustomUserAgent != "" {
					fmt.Fprintf(&b, "    customUserAgent: %s\n", yamlStr(upstream.CustomUserAgent))
				}
				if upstream.CustomClient != "" {
					fmt.Fprintf(&b, "    customClient: %s\n", yamlStr(upstream.CustomClient))
				}
				if upstream.CustomClientVersion != "" {
					fmt.Fprintf(&b, "    customClientVersion: %s\n", yamlStr(upstream.CustomClientVersion))
				}
				if upstream.CustomDeviceName != "" {
					fmt.Fprintf(&b, "    customDeviceName: %s\n", yamlStr(upstream.CustomDeviceName))
				}
				if upstream.CustomDeviceId != "" {
					fmt.Fprintf(&b, "    customDeviceId: %s\n", yamlStr(upstream.CustomDeviceId))
				}
			}
			if !upstream.FollowRedirects {
				fmt.Fprintf(&b, "    followRedirects: false\n")
			}
			if upstream.ProxyID != "" {
				fmt.Fprintf(&b, "    proxyId: %s\n", yamlStr(upstream.ProxyID))
			}
			if upstream.PriorityMetadata {
				fmt.Fprintf(&b, "    priorityMetadata: true\n")
			}
			if upstream.MaxConcurrent > 0 {
				fmt.Fprintf(&b, "    maxConcurrent: %d\n", upstream.MaxConcurrent)
			}
			if upstream.PagedScan {
				fmt.Fprintf(&b, "    pagedScan: true\n")
			}
		}
	}
	return b.String()
}
