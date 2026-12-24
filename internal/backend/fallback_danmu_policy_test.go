package backend

import (
	"net/http"
	"testing"
)

func TestNonAdminFallbackAllowsCanonicalDanmuGETAndHEAD(t *testing.T) {
	path := "/emby/api/danmu/0123456789abcdef0123456789abcdef"

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			if !fallbackAllowedForRole("user", method, path) {
				t.Fatalf("fallbackAllowedForRole(user, %q, %q) = false, want true", method, path)
			}
		})
	}
}

func TestNonAdminFallbackDeniesDanmuPOSTMalformedAndExtraSegments(t *testing.T) {
	canonicalPath := "/emby/api/danmu/0123456789abcdef0123456789abcdef"
	tests := []struct {
		name   string
		method string
		path   string
	}{
		{name: "post", method: http.MethodPost, path: canonicalPath},
		{name: "short item id", method: http.MethodGet, path: "/emby/api/danmu/0123456789abcdef0123456789abcde"},
		{name: "non-hex item id", method: http.MethodGet, path: "/emby/api/danmu/0123456789abcdef0123456789abcdefg"},
		{name: "extra path segment", method: http.MethodGet, path: canonicalPath + "/extra"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if fallbackAllowedForRole("user", tt.method, tt.path) {
				t.Fatalf("fallbackAllowedForRole(user, %q, %q) = true, want false", tt.method, tt.path)
			}
		})
	}
}

func TestParentalFallbackStillDeniesCanonicalDanmuRoute(t *testing.T) {
	path := "/emby/api/danmu/0123456789abcdef0123456789abcdef"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			if parentalFallbackAllowed(method, path) {
				t.Fatalf("parentalFallbackAllowed(%q, %q) = true, want false", method, path)
			}
		})
	}
}
