package backend

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigLoggingLevelMigrationAndValidation(t *testing.T) {
	legacy, err := parseConfigYAML("server:\n  name: test\nadmin:\n  username: admin\n  password: secret\n")
	if err != nil {
		t.Fatalf("parse legacy config: %v", err)
	}
	if legacy.loggingLevelSet {
		t.Fatal("legacy config unexpectedly marks logging level as explicit")
	}
	if err := validateLogLevel("trace"); err == nil {
		t.Fatal("unsupported persisted log level was accepted")
	}
	for _, level := range []string{"off", "error", "warn", "info", "debug"} {
		if err := validateLogLevel(level); err != nil {
			t.Errorf("valid level %q rejected: %v", level, err)
		}
	}

	legacy.Logging.Level = "info"
	serialized := renderConfigYAML(legacy)
	if !strings.Contains(serialized, "logging:\n  level: 'info'") {
		t.Fatalf("serialized config missing migrated default level: %s", serialized)
	}
	reloaded, err := parseConfigYAML(serialized)
	if err != nil {
		t.Fatalf("parse migrated config: %v", err)
	}
	if reloaded.Logging.Level != "info" || !reloaded.loggingLevelSet {
		t.Fatalf("round-trip logging level = %q (explicit %t), want info (true)", reloaded.Logging.Level, reloaded.loggingLevelSet)
	}

	dir := t.TempDir()
	// Legacy config with IDs already present and a read-only directory must still
	// start: missing logging.level defaults in memory to info without Save().
	legacyYAML := "server:\n  id: server-id\n  name: test\nadmin:\n  username: admin\n  password: secret\n"
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(legacyYAML), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	store, err := loadConfigStore(path)
	if err != nil {
		t.Fatalf("load read-only legacy config: %v", err)
	}
	if got := store.Snapshot().Logging.Level; got != "info" {
		t.Fatalf("default log level = %q, want info", got)
	}
	_ = os.Chmod(dir, 0o755)
	migratedBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read legacy config: %v", err)
	}
	if string(migratedBytes) != legacyYAML {
		t.Fatalf("legacy config was rewritten on disk without an ID change: %s", migratedBytes)
	}
	invalidPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(invalidPath, []byte("server:\n  name: test\nadmin:\n  username: admin\n  password: secret\nlogging:\n  level: trace\n"), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	if _, err := loadConfigStore(invalidPath); err == nil {
		t.Fatal("load accepted unsupported persisted log level")
	}
}

func TestAdminLogLevelUpdatePersistsAndAppliesImmediately(t *testing.T) {
	dataDir := t.TempDir()
	config := Config{
		Path:     dataDir + "/config.yaml",
		DataDir:  dataDir,
		Server:   ServerConfig{Port: 8096, Name: "test", ID: "server-id", ResourceProfile: standardProfile},
		Admin:    AdminConfig{Username: "admin", Password: "secret"},
		Playback: PlaybackConfig{Mode: "proxy"},
		Logging:  LoggingConfig{Level: "info"},
		Timeouts: TimeoutsConfig{API: 30000, Global: 15000, Login: 30000, HealthCheck: 30000, HealthInterval: 60000, SearchGracePeriod: 3000, MetadataGracePeriod: 3000},
	}
	logger := NewLogger(LogConfig{DataDir: dataDir, Level: "info", FileLevel: "info"})
	defer logger.Close()
	pool := NewUpstreamPool(config, logger)
	defer pool.stopHealthChecks()
	app := &App{ConfigStore: &ConfigStore{config: &config}, Logger: logger, Upstream: pool}

	get := httptest.NewRecorder()
	app.handleAdminSettings(get, httptest.NewRequest("GET", "/admin/api/settings", nil))
	var settings map[string]any
	if err := json.Unmarshal(get.Body.Bytes(), &settings); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if settings["logLevel"] != "info" {
		t.Fatalf("default logLevel = %v, want info", settings["logLevel"])
	}

	update := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		app.handleAdminSettingsUpdate(response, httptest.NewRequest("PUT", "/admin/api/settings", strings.NewReader(body)))
		return response
	}
	if response := update(`{"logLevel":"invalid"}`); response.Code != 400 {
		t.Fatalf("invalid logLevel status = %d, want 400", response.Code)
	}
	if response := update(`{"logLevel":"debug"}`); response.Code != 200 {
		t.Fatalf("debug update status = %d, body = %s", response.Code, response.Body.String())
	}
	if got := app.ConfigStore.Snapshot().Logging.Level; got != "debug" {
		t.Fatalf("saved log level = %q, want debug", got)
	}
	logger.Debugf("visible after hot update")
	if entries := logger.Entries(10); len(entries) == 0 || entries[len(entries)-1].Message != "visible after hot update" {
		t.Fatal("debug log did not appear after live level update")
	}
	persistedBytes, err := os.ReadFile(config.Path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	persisted, err := parseConfigYAML(string(persistedBytes))
	if err != nil || persisted.Logging.Level != "debug" {
		t.Fatalf("persisted log level = %q, parse error = %v", persisted.Logging.Level, err)
	}

	if response := update(`{"logLevel":"off"}`); response.Code != 200 {
		t.Fatalf("off update status = %d, body = %s", response.Code, response.Body.String())
	}
	before := len(logger.Entries(10))
	logger.Errorf("suppressed after off")
	if got := len(logger.Entries(10)); got != before {
		t.Fatalf("off level retained log entry: count %d -> %d", before, got)
	}
}

func TestLoggerSetLevelHotSwitchChangesFileFiltering(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("FILE_LOG_LEVEL", "")
	dataDir := t.TempDir()
	logger := NewLogger(LogConfig{Level: "error", FileLevel: "error", DataDir: dataDir})
	defer func() { _ = logger.Close() }()

	logger.Infof("filtered-before-switch")
	logger.SetLevel("warn")
	logger.Infof("filtered-at-warn")
	logger.Warnf("warning-after-switch")
	logger.SetLevel("debug")
	logger.Debugf("debug-after-switch")
	logger.SetLevel("off")
	logger.Errorf("filtered-at-off")
	if err := logger.Close(); err != nil {
		t.Fatalf("close logger: %v", err)
	}

	contents, err := os.ReadFile(filepath.Join(dataDir, "emby-in-one.log"))
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	logText := string(contents)
	for _, want := range []string{"warning-after-switch", "debug-after-switch"} {
		if !strings.Contains(logText, want) {
			t.Errorf("log file missing %q after level switch", want)
		}
	}
	for _, unwanted := range []string{"filtered-before-switch", "filtered-at-warn", "filtered-at-off"} {
		if strings.Contains(logText, unwanted) {
			t.Errorf("log file unexpectedly contains %q", unwanted)
		}
	}
}
