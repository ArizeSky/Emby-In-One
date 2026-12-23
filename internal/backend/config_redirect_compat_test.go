package backend

import (
	"strings"
	"testing"
)

func TestParseConfigYAMLMigratesLegacyDirectRedirect(t *testing.T) {
	tests := []struct {
		name            string
		directRedirect  string
		followRedirects string
		playbackMode    string
		wantMode        string
		wantFollow      bool
	}{
		{name: "legacy true", directRedirect: "true", wantMode: "redirect", wantFollow: true},
		{name: "legacy false", directRedirect: "false", wantFollow: true},
		{name: "legacy true with follow disabled", directRedirect: "true", followRedirects: "false", wantMode: "redirect", wantFollow: false},
		{name: "explicit mode wins", directRedirect: "true", playbackMode: "proxy", wantMode: "proxy", wantFollow: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{"upstream:", "  - name: test", "    url: http://example.test"}
			if tt.playbackMode != "" {
				lines = append(lines, "    playbackMode: "+tt.playbackMode)
			}
			if tt.followRedirects != "" {
				lines = append(lines, "    followRedirects: "+tt.followRedirects)
			}
			lines = append(lines, "    directRedirect: "+tt.directRedirect)
			cfg, err := parseConfigYAML(strings.Join(lines, string(rune(10))))
			if err != nil {
				t.Fatalf("parseConfigYAML() error = %v", err)
			}
			if len(cfg.Upstream) != 1 {
				t.Fatalf("parsed %d upstreams, want 1", len(cfg.Upstream))
			}
			if got := cfg.Upstream[0].PlaybackMode; got != tt.wantMode {
				t.Errorf("PlaybackMode = %q, want %q", got, tt.wantMode)
			}
			if got := cfg.Upstream[0].FollowRedirects; got != tt.wantFollow {
				t.Errorf("FollowRedirects = %t, want %t", got, tt.wantFollow)
			}
		})
	}
}

func TestConfigYAMLRoundTripMigratesLegacyDirectRedirect(t *testing.T) {
	tests := []struct {
		name            string
		playbackMode    string
		followRedirects string
		wantMode        string
		wantFollow      bool
	}{
		{name: "legacy redirect", followRedirects: "true", wantMode: "redirect", wantFollow: true},
		{name: "explicit mode wins", playbackMode: "proxy", followRedirects: "false", wantMode: "proxy", wantFollow: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{"upstream:", "  - name: test", "    url: http://example.test"}
			if tt.playbackMode != "" {
				lines = append(lines, "    playbackMode: "+tt.playbackMode)
			}
			lines = append(lines, "    followRedirects: "+tt.followRedirects, "    directRedirect: true")
			cfg, err := parseConfigYAML(strings.Join(lines, string(rune(10))))
			if err != nil {
				t.Fatalf("parseConfigYAML() error = %v", err)
			}
			serialized := renderConfigYAML(cfg)
			if strings.Contains(serialized, "directRedirect:") {
				t.Errorf("serialized config retained legacy directRedirect key: %s", serialized)
			}
			if !strings.Contains(serialized, "    playbackMode: '"+tt.wantMode+"'") {
				t.Errorf("serialized config omitted playbackMode %q: %s", tt.wantMode, serialized)
			}
			if got := strings.Contains(serialized, "    followRedirects: false"); got != !tt.wantFollow {
				t.Errorf("serialized followRedirects presence = %t, want %t", got, !tt.wantFollow)
			}
			roundTripped, err := parseConfigYAML(serialized)
			if err != nil {
				t.Fatalf("parseConfigYAML(round trip) error = %v", err)
			}
			if len(roundTripped.Upstream) != 1 {
				t.Fatalf("round trip parsed %d upstreams, want 1", len(roundTripped.Upstream))
			}
			if got := roundTripped.Upstream[0].PlaybackMode; got != tt.wantMode {
				t.Errorf("round-trip PlaybackMode = %q, want %q", got, tt.wantMode)
			}
			if got := roundTripped.Upstream[0].FollowRedirects; got != tt.wantFollow {
				t.Errorf("round-trip FollowRedirects = %t, want %t", got, tt.wantFollow)
			}
		})
	}
}

func TestAdminDirectRedirectMigratesToPlaybackMode(t *testing.T) {
	legacyTrue, legacyFalse, followFalse, followTrue := true, false, false, true
	playbackProxy, playbackEmpty := "proxy", ""
	tests := []struct {
		name        string
		body        adminUpstreamInput
		initialMode string
		wantMode    string
		wantFollow  bool
	}{
		{name: "legacy enabled", body: adminUpstreamInput{DirectRedirect: &legacyTrue}, wantMode: "redirect", wantFollow: true},
		{name: "legacy disabled", body: adminUpstreamInput{DirectRedirect: &legacyFalse}, wantFollow: true},
		{name: "legacy disabled clears redirect mode", initialMode: "redirect", body: adminUpstreamInput{DirectRedirect: &legacyFalse}, wantMode: "", wantFollow: true},
		{name: "new playback mode takes precedence", body: adminUpstreamInput{DirectRedirect: &legacyTrue, PlaybackMode: &playbackProxy}, wantMode: "proxy", wantFollow: true},
		{name: "explicit inheritance takes precedence", body: adminUpstreamInput{DirectRedirect: &legacyTrue, PlaybackMode: &playbackEmpty}, wantMode: "", wantFollow: true},
		{name: "followRedirects is independent", body: adminUpstreamInput{DirectRedirect: &legacyTrue, FollowRedirects: &followFalse}, wantMode: "redirect", wantFollow: false},
		{name: "canonical follow enabled", body: adminUpstreamInput{FollowRedirects: &followTrue}, initialMode: "proxy", wantMode: "proxy", wantFollow: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, isCreate := range []bool{false, true} {
				draft := UpstreamConfig{PlaybackMode: tt.initialMode, FollowRedirects: true}
				applyAdminUpstreamInput(&draft, tt.body, isCreate)
				if draft.PlaybackMode != tt.wantMode {
					t.Errorf("PlaybackMode after isCreate=%t = %q, want %q", isCreate, draft.PlaybackMode, tt.wantMode)
				}
				if draft.FollowRedirects != tt.wantFollow {
					t.Errorf("FollowRedirects after isCreate=%t = %t, want %t", isCreate, draft.FollowRedirects, tt.wantFollow)
				}
			}
		})
	}
}
