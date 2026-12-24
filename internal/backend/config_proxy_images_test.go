package backend

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlaybackProxyImagesConfigYAMLRoundTrip(t *testing.T) {
	legacy, err := parseConfigYAML("playback:\n  mode: 'direct'\n")
	if err != nil {
		t.Fatalf("parse legacy config: %v", err)
	}
	if legacy.Playback.ProxyImages {
		t.Fatal("proxyImages should default to false for legacy configs")
	}

	enabled, err := parseConfigYAML("playback:\n  mode: 'direct'\n  proxyImages: true\n")
	if err != nil {
		t.Fatalf("parse enabled config: %v", err)
	}
	if !enabled.Playback.ProxyImages {
		t.Fatal("proxyImages was not parsed as true")
	}

	rendered := renderConfigYAML(enabled)
	if !strings.Contains(rendered, "  proxyImages: true\n") {
		t.Fatalf("rendered config omitted proxyImages:\n%s", rendered)
	}
	parsedAgain, err := parseConfigYAML(rendered)
	if err != nil {
		t.Fatalf("parse rendered config: %v", err)
	}
	if !parsedAgain.Playback.ProxyImages {
		t.Fatal("proxyImages did not survive YAML render/parse round trip")
	}

	legacyRendered := renderConfigYAML(legacy)
	if !strings.Contains(legacyRendered, "  proxyImages: false\n") {
		t.Fatalf("rendered legacy config should persist the false default:\n%s", legacyRendered)
	}
}

func TestProxyImagesYAMLRejectsInvalidBooleans(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "global", raw: strings.Join([]string{"playback:", "  proxyImages: maybe"}, string(rune(10)))},
		{name: "upstream", raw: strings.Join([]string{"upstream:", "  - id: one", "    proxyImages: maybe"}, string(rune(10)))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseConfigYAML(tc.raw); err == nil {
				t.Fatal("invalid proxyImages boolean was accepted")
			}
		})
	}
}

func TestUpstreamProxyImagesYAMLRoundTrip(t *testing.T) {
	proxy := true
	direct := false
	cfg := &Config{
		Playback: PlaybackConfig{ProxyImages: true},
		Upstream: []UpstreamConfig{
			{ID: "inherit", Name: "Inherited", URL: "http://inherit.example"},
			{ID: "direct", Name: "Direct", URL: "http://direct.example", ProxyImages: &direct},
			{ID: "proxy", Name: "Proxy", URL: "http://proxy.example", ProxyImages: &proxy},
		},
	}

	rendered := renderConfigYAML(cfg)
	if !strings.Contains(rendered, "    proxyImages: false\n") || !strings.Contains(rendered, "    proxyImages: true\n") {
		t.Fatalf("rendered config omitted an explicit upstream override:\n%s", rendered)
	}
	parsed, err := parseConfigYAML(rendered)
	if err != nil {
		t.Fatalf("parse rendered config: %v", err)
	}
	if len(parsed.Upstream) != 3 {
		t.Fatalf("parsed %d upstreams, want 3", len(parsed.Upstream))
	}
	if parsed.Upstream[0].ProxyImages != nil {
		t.Fatalf("inherited override = %v, want nil", *parsed.Upstream[0].ProxyImages)
	}
	if parsed.Upstream[1].ProxyImages == nil || *parsed.Upstream[1].ProxyImages {
		t.Fatalf("direct override = %v, want explicit false", parsed.Upstream[1].ProxyImages)
	}
	if parsed.Upstream[2].ProxyImages == nil || !*parsed.Upstream[2].ProxyImages {
		t.Fatalf("proxy override = %v, want explicit true", parsed.Upstream[2].ProxyImages)
	}
	if !effectiveProxyImages(parsed.Playback.ProxyImages, parsed.Upstream[0].ProxyImages) ||
		effectiveProxyImages(parsed.Playback.ProxyImages, parsed.Upstream[1].ProxyImages) ||
		!effectiveProxyImages(parsed.Playback.ProxyImages, parsed.Upstream[2].ProxyImages) {
		t.Fatal("effective upstream values did not preserve inherit/direct/proxy behavior")
	}

	cloned := cloneConfig(*parsed)
	if cloned.Upstream[1].ProxyImages == parsed.Upstream[1].ProxyImages {
		t.Fatal("cloneConfig shared the upstream image override pointer")
	}
}

func TestUpstreamImageOverridesSurviveYAMLComments(t *testing.T) {
	cfg, err := parseConfigYAML(`playback:
  mode: direct
  proxyImages: true
upstream:
  - id: first
    playbackMode: proxy
# The next server follows the global playback mode.
  - id: second
    proxyImages: false
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Upstream) != 2 || cfg.Upstream[0].ID != "first" || cfg.Upstream[1].ID != "second" {
		t.Fatal("a comment between upstreams changed their IDs")
	}
	first, second := cfg.Upstream[0], cfg.Upstream[1]
	if first.PlaybackMode != "proxy" || first.ProxyImages != nil || second.PlaybackMode != "" || upstreamProxyImagesMode(second.ProxyImages) != "direct" {
		t.Fatal("playback and image overrides must stay on their own servers")
	}
}

func TestUpstreamNullProxyImagesInheritsGlobal(t *testing.T) {
	for _, value := range []string{"", "~", "null", "Null", "NULL"} {
		cfg, err := parseConfigYAML("playback:\n  proxyImages: true\nupstream:\n  - id: one\n    proxyImages: " + value + " # inherit\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Upstream[0].ProxyImages != nil {
			t.Errorf("proxyImages: %q should inherit global true", value)
		}
	}
}

func TestAdminUpstreamProxyImagesModeMappingAndValidation(t *testing.T) {
	for _, test := range []struct {
		mode string
		want *bool
	}{
		{mode: "inherit", want: nil},
		{mode: "direct", want: testBoolPointer(false)},
		{mode: "proxy", want: testBoolPointer(true)},
	} {
		for _, isCreate := range []bool{true, false} {
			operation := "update"
			if isCreate {
				operation = "create"
			}
			t.Run(operation+"/"+test.mode, func(t *testing.T) {
				mode := test.mode
				if err := validateProxyImagesMode(mode); err != nil {
					t.Fatalf("validate proxyImagesMode %q: %v", mode, err)
				}
				current := true
				draft := UpstreamConfig{ProxyImages: &current}
				applyAdminUpstreamInput(&draft, adminUpstreamInput{ProxyImagesMode: &mode}, isCreate)
				if mode == "inherit" {
					if draft.ProxyImages != nil {
						t.Fatalf("inherit left override %v, want nil", *draft.ProxyImages)
					}
					return
				}
				if draft.ProxyImages == nil || *draft.ProxyImages != *test.want {
					t.Fatalf("override = %v, want %t", draft.ProxyImages, *test.want)
				}
			})
		}
	}
	if err := validateProxyImagesMode("invalid"); err == nil {
		t.Fatal("invalid proxyImagesMode was accepted")
	}

	existing := true
	draft := UpstreamConfig{ProxyImages: &existing}
	applyAdminUpstreamInput(&draft, adminUpstreamInput{}, false)
	if draft.ProxyImages == nil || !*draft.ProxyImages {
		t.Fatal("omitting proxyImagesMode from an update changed the existing override")
	}
	effectiveEcho := false
	draft.ProxyImages = testBoolPointer(true)
	applyAdminUpstreamInput(&draft, adminUpstreamInput{ProxyImages: &effectiveEcho}, false)
	if draft.ProxyImages == nil || !*draft.ProxyImages {
		t.Fatal("read-only effective proxyImages echo changed the saved override")
	}
}

func testBoolPointer(value bool) *bool { return &value }

func TestNormalizeUpstreamKeepsPlaybackModeInheritance(t *testing.T) {
	cfg := Config{Playback: PlaybackConfig{Mode: "direct"}}
	upstream := UpstreamConfig{Name: "test", URL: "http://example.test"}
	normalizeUpstream(&upstream, 0, &cfg)
	if upstream.PlaybackMode != "" {
		t.Fatalf("normalized inherited PlaybackMode = %q, want empty", upstream.PlaybackMode)
	}

	app := &App{ConfigStore: &ConfigStore{config: &cfg}}
	client := &UpstreamClient{Config: upstream}
	if got := app.streamPlaybackMode(client); got != "direct" {
		t.Fatalf("inherited playback mode with global direct = %q, want direct", got)
	}
	if err := app.ConfigStore.Mutate(func(current *Config) error {
		current.Playback.Mode = "redirect"
		return nil
	}); err != nil {
		t.Fatalf("change global playback mode: %v", err)
	}
	if got := app.streamPlaybackMode(client); got != "redirect" {
		t.Fatalf("inherited playback mode after global change = %q, want redirect", got)
	}
}

func TestLegacyNormalizedPlaybackModeUsesOldSaveShape(t *testing.T) {
	// The old normalizer filled an omitted upstream mode from the global mode,
	// while the old renderer omitted that equal value. An old saved file therefore
	// has no playbackMode key for an inherited upstream; keep that shape dynamic.
	raw := strings.Join([]string{
		"playback:",
		"  mode: redirect",
		"upstream:",
		"  - id: inherited",
		"    url: http://example.test",
	}, string(rune(10)))
	cfg, err := parseConfigYAML(raw)
	if err != nil {
		t.Fatal(err)
	}
	upstream := &cfg.Upstream[0]
	normalizeUpstream(upstream, 0, cfg)
	if upstream.PlaybackMode != "" {
		t.Fatalf("old normalized inherited PlaybackMode = %q, want empty", upstream.PlaybackMode)
	}

	app := &App{ConfigStore: &ConfigStore{config: cfg}}
	client := &UpstreamClient{Config: *upstream}
	if got := app.streamPlaybackMode(client); got != "redirect" {
		t.Fatalf("inherited old saved playback mode = %q, want redirect", got)
	}
	if err := app.ConfigStore.Mutate(func(current *Config) error {
		current.Playback.Mode = "direct"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := app.streamPlaybackMode(client); got != "direct" {
		t.Fatalf("inherited old saved playback mode after global change = %q, want direct", got)
	}

	// A serialized mode that differed from the old global setting was emitted by
	// the old renderer and may be an intentional upstream override; never erase it.
	explicitRaw := strings.Join([]string{
		"playback:",
		"  mode: redirect",
		"upstream:",
		"  - id: explicit",
		"    url: http://example.test",
		"    playbackMode: direct",
	}, string(rune(10)))
	explicit, err := parseConfigYAML(explicitRaw)
	if err != nil {
		t.Fatal(err)
	}
	normalizeUpstream(&explicit.Upstream[0], 0, explicit)
	if explicit.Upstream[0].PlaybackMode != "direct" {
		t.Fatalf("serialized explicit PlaybackMode = %q, want direct", explicit.Upstream[0].PlaybackMode)
	}
}

func TestConfigYAMLPreservesExplicitUpstreamModeMatchingGlobal(t *testing.T) {
	cfg := &Config{
		Playback: PlaybackConfig{Mode: "direct"},
		Upstream: []UpstreamConfig{{Name: "test", URL: "http://example.test", PlaybackMode: "direct"}},
	}
	rendered := renderConfigYAML(cfg)
	if !strings.Contains(rendered, "    playbackMode: 'direct'\n") {
		t.Fatalf("rendered config omitted explicit upstream mode matching global:\n%s", rendered)
	}

	parsed, err := parseConfigYAML(rendered)
	if err != nil {
		t.Fatalf("parse rendered config: %v", err)
	}
	if len(parsed.Upstream) != 1 {
		t.Fatalf("parsed %d upstreams, want 1", len(parsed.Upstream))
	}
	if got := parsed.Upstream[0].PlaybackMode; got != "direct" {
		t.Fatalf("round-trip explicit upstream PlaybackMode = %q, want direct", got)
	}
}

func TestAdminUpstreamProxyImagesModeListEffectiveValue(t *testing.T) {
	direct := false
	proxy := true
	app := &App{
		ConfigStore: &ConfigStore{config: &Config{
			Playback: PlaybackConfig{ProxyImages: true},
			Upstream: []UpstreamConfig{
				{ID: "inherit", Name: "Inherited"},
				{ID: "direct", Name: "Direct", ProxyImages: &direct},
				{ID: "proxy", Name: "Proxy", ProxyImages: &proxy},
			},
		}},
		Upstream: &UpstreamPool{},
	}
	response := httptest.NewRecorder()
	app.handleAdminUpstreamList(response, httptest.NewRequest("GET", "/admin/api/upstream", nil))
	if response.Code != 200 {
		t.Fatalf("GET upstream list status = %d, body = %s", response.Code, response.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode upstream list: %v", err)
	}
	wantModes := []string{"inherit", "direct", "proxy"}
	wantEffective := []bool{true, false, true}
	if len(rows) != len(wantModes) {
		t.Fatalf("upstream list has %d rows, want %d", len(rows), len(wantModes))
	}
	for i, row := range rows {
		if row["proxyImagesMode"] != wantModes[i] {
			t.Errorf("row %d proxyImagesMode = %v, want %q", i, row["proxyImagesMode"], wantModes[i])
		}
		if row["proxyImages"] != wantEffective[i] {
			t.Errorf("row %d effective proxyImages = %v, want %t", i, row["proxyImages"], wantEffective[i])
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("encode list row %d: %v", i, err)
		}
		req := httptest.NewRequest("PUT", "/admin/api/upstream/"+wantModes[i], strings.NewReader(string(encoded)))
		var echoed adminUpstreamInput
		if err := decodeStrictAdminJSON(req, &echoed); err != nil {
			t.Errorf("decode echoed list row %d: %v", i, err)
		}
	}
}

func TestAdminUpstreamProxyImagesModeInvalidRejectedByCreateAndUpdate(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			cfg := &Config{Upstream: []UpstreamConfig{{ID: "server-1", Name: "Server", ProxyImages: testBoolPointer(true)}}}
			app := &App{ConfigStore: &ConfigStore{config: cfg}}
			body := "{\"proxyImagesMode\":\"sometimes\"}"
			req := httptest.NewRequest("POST", "/admin/api/upstream", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			if operation == "create" {
				app.handleAdminUpstreamCreate(response, req)
			} else {
				req.SetPathValue("id", "server-1")
				app.handleAdminUpstreamUpdate(response, req)
			}
			if response.Code != 400 {
				t.Fatalf("%s with invalid proxyImagesMode status = %d, body = %s", operation, response.Code, response.Body.String())
			}
			saved := app.ConfigStore.Snapshot().Upstream
			if len(saved) != 1 || saved[0].ProxyImages == nil || !*saved[0].ProxyImages {
				t.Fatal("invalid proxyImagesMode changed the saved upstream config")
			}
		})
	}
}

func readSavedImageConfig(t *testing.T, path string) *Config {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfigYAML(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestAdminUpstreamProxyImagesSavedAndApplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &Config{Path: path, Playback: PlaybackConfig{Mode: "direct", ProxyImages: true}}
	app := &App{ConfigStore: &ConfigStore{config: cfg}, Upstream: &UpstreamPool{}}
	defer app.Upstream.stopHealthChecks()

	// Passthrough without captured identity defers login. No upstream is needed.
	for _, step := range []struct {
		name, body, playbackMode, imagesMode string
		wantHandoff                          bool
	}{
		{"create", `{"name":"Local","url":"http://127.0.0.1:1","username":"test","playbackMode":"direct","proxyImagesMode":"direct"}`, "direct", "direct", true},
		{"legacy partial update", `{"proxyImages":true,"directRedirect":false}`, "direct", "direct", true},
		{"inherit playback", `{"playbackMode":"","proxyImagesMode":"proxy"}`, "", "proxy", false},
		{"inherit images", `{"proxyImagesMode":"inherit"}`, "", "inherit", false},
		{"force proxy playback", `{"playbackMode":"proxy","proxyImagesMode":"direct"}`, "proxy", "direct", false},
	} {
		response := httptest.NewRecorder()
		if step.name == "create" {
			app.handleAdminUpstreamCreate(response, httptest.NewRequest("POST", "/admin/api/upstream", strings.NewReader(step.body)))
		} else {
			id := app.ConfigStore.Snapshot().Upstream[0].ID
			req := httptest.NewRequest("PUT", "/admin/api/upstream/"+id, strings.NewReader(step.body))
			req.SetPathValue("id", id)
			app.handleAdminUpstreamUpdate(response, req)
		}
		if response.Code != 200 {
			t.Fatalf("%s returned %d: %s", step.name, response.Code, response.Body.String())
		}
		saved := readSavedImageConfig(t, path)
		if len(saved.Upstream) != 1 || saved.Playback != cfg.Playback {
			t.Fatalf("%s changed the server count or global settings", step.name)
		}
		server := saved.Upstream[0]
		if server.PlaybackMode != step.playbackMode || upstreamProxyImagesMode(server.ProxyImages) != step.imagesMode {
			t.Errorf("%s saved playback=%q images=%q", step.name, server.PlaybackMode, upstreamProxyImagesMode(server.ProxyImages))
		}
		client := app.Upstream.ClientByID(server.ID)
		if client == nil || app.imageHandoffEnabled(imageRequest("item"), client) != step.wantHandoff {
			t.Errorf("%s did not apply the saved routing settings to the live client", step.name)
		}
	}
}

func TestAdminSettingsProxyImagesGetAndUpdate(t *testing.T) {
	config := &Config{
		Path:           filepath.Join(t.TempDir(), "config.yaml"),
		DataDir:        "custom #1/data",
		dataDirSetting: "custom #1/data",
		Playback:       PlaybackConfig{Mode: "direct"},
		Timeouts: TimeoutsConfig{
			API:                 30000,
			Global:              15000,
			Login:               30000,
			HealthCheck:         30000,
			HealthInterval:      60000,
			SearchGracePeriod:   3000,
			MetadataGracePeriod: 3000,
		},
	}
	pool := &UpstreamPool{}
	defer pool.stopHealthChecks()
	app := &App{
		ConfigStore: &ConfigStore{config: config},
		Upstream:    pool,
	}

	getSettings := func() map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		app.handleAdminSettings(response, httptest.NewRequest("GET", "/admin/api/settings", nil))
		if response.Code != 200 {
			t.Fatalf("GET settings status = %d, want 200", response.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode GET settings: %v", err)
		}
		return body
	}
	if got := getSettings()["proxyImages"]; got != false {
		t.Fatalf("GET proxyImages = %v, want false", got)
	}

	update := httptest.NewRequest("PUT", "/admin/api/settings", strings.NewReader("{\"proxyImages\":true}"))
	update.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	app.handleAdminSettingsUpdate(response, update)
	if response.Code != 200 {
		t.Fatalf("PUT settings status = %d, body = %s", response.Code, response.Body.String())
	}
	if !app.ConfigStore.Snapshot().Playback.ProxyImages {
		t.Fatal("PUT proxyImages=true was not persisted in config")
	}
	if got := getSettings()["proxyImages"]; got != true {
		t.Fatalf("GET proxyImages after update = %v, want true", got)
	}
	persisted := readSavedImageConfig(t, config.Path)
	if !persisted.Playback.ProxyImages || persisted.DataDir != config.DataDir {
		t.Errorf("saved proxyImages = %t, dataDir = %q, want true and %q", persisted.Playback.ProxyImages, persisted.DataDir, config.DataDir)
	}

	// An unrelated partial settings update must leave proxyImages unchanged.
	update = httptest.NewRequest("PUT", "/admin/api/settings", strings.NewReader("{\"serverName\":\"test\"}"))
	update.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	app.handleAdminSettingsUpdate(response, update)
	if response.Code != 200 {
		t.Fatalf("partial PUT settings status = %d, body = %s", response.Code, response.Body.String())
	}
	if !app.ConfigStore.Snapshot().Playback.ProxyImages {
		t.Fatal("omitting proxyImages unexpectedly reset the saved value")
	}

	update = httptest.NewRequest("PUT", "/admin/api/settings", strings.NewReader("{\"proxyImages\":false}"))
	update.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	app.handleAdminSettingsUpdate(response, update)
	if response.Code != 200 {
		t.Fatalf("PUT proxyImages=false status = %d, body = %s", response.Code, response.Body.String())
	}
	if app.ConfigStore.Snapshot().Playback.ProxyImages {
		t.Fatal("PUT proxyImages=false was not persisted in config")
	}
}
