package backend

import (
	"strings"
	"testing"
)

func TestParseConfigYAMLIgnoresLegacyDirectRedirect(t *testing.T) {
	tests := []struct {
		name            string
		directRedirect  string
		followRedirects string
		wantFollow      bool
	}{
		{name: "legacy true with default follow setting", directRedirect: "true", wantFollow: true},
		{name: "legacy false with default follow setting", directRedirect: "false", wantFollow: true},
		{name: "legacy true with follow disabled", directRedirect: "true", followRedirects: "false", wantFollow: false},
		{name: "legacy false with follow disabled", directRedirect: "false", followRedirects: "false", wantFollow: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := "upstream:\n  - name: test\n    url: http://example.test\n"
			if tt.followRedirects != "" {
				raw += "    followRedirects: " + tt.followRedirects + "\n"
			}
			raw += "    directRedirect: " + tt.directRedirect + "\n"

			cfg, err := parseConfigYAML(raw)
			if err != nil {
				t.Fatalf("parseConfigYAML() error = %v", err)
			}
			if len(cfg.Upstream) != 1 {
				t.Fatalf("parsed %d upstreams, want 1", len(cfg.Upstream))
			}
			if got := cfg.Upstream[0].FollowRedirects; got != tt.wantFollow {
				t.Errorf("FollowRedirects = %t, want %t", got, tt.wantFollow)
			}
		})
	}
}

func TestConfigYAMLRoundTripKeepsFollowRedirectsCanonical(t *testing.T) {
	tests := []struct {
		name            string
		followRedirects string
		wantFollow      bool
		wantSerialized  string
	}{
		{name: "enabled by default", followRedirects: "true", wantFollow: true},
		{name: "explicitly disabled", followRedirects: "false", wantFollow: false, wantSerialized: "    followRedirects: false\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := "upstream:\n  - name: test\n    url: http://example.test\n    followRedirects: " + tt.followRedirects + "\n    directRedirect: true\n"
			cfg, err := parseConfigYAML(raw)
			if err != nil {
				t.Fatalf("parseConfigYAML() error = %v", err)
			}

			serialized := renderConfigYAML(cfg)
			if strings.Contains(serialized, "directRedirect:") {
				t.Errorf("serialized config retained legacy directRedirect key:\n%s", serialized)
			}
			if got := strings.Contains(serialized, "    followRedirects: false\n"); got != (tt.wantSerialized != "") {
				t.Errorf("serialized followRedirects presence = %t, want %t", got, tt.wantSerialized != "")
			}
			if tt.wantSerialized != "" && !strings.Contains(serialized, tt.wantSerialized) {
				t.Errorf("serialized config missing canonical setting %q:\n%s", tt.wantSerialized, serialized)
			}

			roundTripped, err := parseConfigYAML(serialized)
			if err != nil {
				t.Fatalf("parseConfigYAML(round trip) error = %v", err)
			}
			if len(roundTripped.Upstream) != 1 {
				t.Fatalf("round trip parsed %d upstreams, want 1", len(roundTripped.Upstream))
			}
			if got := roundTripped.Upstream[0].FollowRedirects; got != tt.wantFollow {
				t.Errorf("round-trip FollowRedirects = %t, want %t", got, tt.wantFollow)
			}
		})
	}
}

func TestAdminDirectRedirectIsLegacyAliasForFollowRedirects(t *testing.T) {
	legacyTrue, legacyFalse, followFalse, followTrue := true, false, false, true
	tests := []struct {
		name string
		body adminUpstreamInput
		want bool
	}{
		{name: "legacy enabled", body: adminUpstreamInput{DirectRedirect: &legacyTrue}, want: true},
		{name: "legacy disabled", body: adminUpstreamInput{DirectRedirect: &legacyFalse}, want: false},
		{name: "canonical field takes precedence", body: adminUpstreamInput{DirectRedirect: &legacyTrue, FollowRedirects: &followFalse}, want: false},
		{name: "canonical enabled", body: adminUpstreamInput{FollowRedirects: &followTrue}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, isCreate := range []bool{false, true} {
				draft := UpstreamConfig{FollowRedirects: true}
				applyAdminUpstreamInput(&draft, tt.body, isCreate)
				if draft.FollowRedirects != tt.want {
					t.Errorf("FollowRedirects after isCreate=%t = %t, want %t", isCreate, draft.FollowRedirects, tt.want)
				}
			}
		})
	}
}
