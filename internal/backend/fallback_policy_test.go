package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFallbackPolicy(t *testing.T) {
	tests := []struct {
		name   string
		role   string
		method string
		path   string
		want   bool
	}{
		// Admin keeps the full passthrough surface.
		{name: "admin management write", role: "admin", method: http.MethodPost, path: "/System/Configuration", want: true},
		{name: "admin library refresh", role: "admin", method: http.MethodPost, path: "/Library/Refresh", want: true},
		{name: "admin delete item", role: "admin", method: http.MethodDelete, path: "/Items/item-1", want: true},
		{name: "admin unknown endpoint", role: "admin", method: http.MethodPost, path: "/Users/u1/UnknownWrite", want: true},

		// A regular user is denied every management surface explicitly.
		{name: "user system configuration", role: "user", method: http.MethodPost, path: "/System/Configuration", want: false},
		{name: "user system read", role: "user", method: http.MethodGet, path: "/System/Info", want: false},
		{name: "user library refresh", role: "user", method: http.MethodPost, path: "/Library/Refresh", want: false},
		{name: "user library read", role: "user", method: http.MethodGet, path: "/Library/MediaFolders", want: false},
		{name: "user scheduled task", role: "user", method: http.MethodPost, path: "/ScheduledTasks/Running/task-1", want: false},
		{name: "user plugin configuration", role: "user", method: http.MethodPost, path: "/Plugins/plugin-1/Configuration", want: false},
		{name: "user create user", role: "user", method: http.MethodPost, path: "/Users/New", want: false},
		{name: "user policy", role: "user", method: http.MethodPost, path: "/Users/u1/Policy", want: false},
		{name: "user password", role: "user", method: http.MethodPost, path: "/Users/u1/Password", want: false},
		{name: "user configuration", role: "user", method: http.MethodPost, path: "/Users/u1/Configuration", want: false},
		{name: "user delete item", role: "user", method: http.MethodDelete, path: "/Items/item-1", want: false},
		{name: "user branding write", role: "user", method: http.MethodPost, path: "/Branding/Configuration", want: false},
		{name: "user branding put", role: "user", method: http.MethodPut, path: "/Branding/Configuration", want: false},
		{name: "user startup", role: "user", method: http.MethodPost, path: "/Startup/Complete", want: false},
		{name: "user environment", role: "user", method: http.MethodPost, path: "/Environment/Configuration", want: false},
		{name: "user unknown read", role: "user", method: http.MethodGet, path: "/Users/u1/CustomEndpoint/item-1", want: false},
		{name: "user unknown write", role: "user", method: http.MethodPost, path: "/Users/u1/UnknownWrite", want: false},
		{name: "unknown role defaults to deny", role: "", method: http.MethodGet, path: "/System/Info", want: false},

		// Common Emby read paths remain available to a regular user.
		{name: "user items", role: "user", method: http.MethodGet, path: "/Users/u1/Items", want: true},
		{name: "user resume items", role: "user", method: http.MethodGet, path: "/Users/u1/Items/Resume", want: true},
		{name: "user latest items head", role: "user", method: http.MethodHead, path: "/Users/u1/Items/Latest", want: true},
		{name: "items collection", role: "user", method: http.MethodGet, path: "/Items", want: true},
		{name: "item detail", role: "user", method: http.MethodGet, path: "/Items/item-1", want: true},
		{name: "item image", role: "user", method: http.MethodHead, path: "/Items/item-1/Images/Primary", want: true},
		{name: "show next up", role: "user", method: http.MethodGet, path: "/Shows/NextUp", want: true},
		{name: "show episodes", role: "user", method: http.MethodGet, path: "/Shows/series-1/Episodes", want: true},
		{name: "person detail", role: "user", method: http.MethodGet, path: "/Persons/person-1", want: true},
		{name: "search hints", role: "user", method: http.MethodGet, path: "/Search/Hints", want: true},
		{name: "genre filter", role: "user", method: http.MethodGet, path: "/Genres", want: true},
		{name: "music genre filter", role: "user", method: http.MethodGet, path: "/MusicGenres", want: true},
		{name: "studio filter", role: "user", method: http.MethodGet, path: "/Studios", want: true},
		{name: "artist filter", role: "user", method: http.MethodGet, path: "/Artists/AlbumArtists", want: true},
		{name: "suggestions", role: "user", method: http.MethodGet, path: "/Users/u1/Suggestions", want: true},
		{name: "branding read", role: "user", method: http.MethodGet, path: "/Branding/Configuration", want: true},
		{name: "branding write still denied", role: "user", method: http.MethodPost, path: "/Branding/Configuration", want: false},
		{name: "genres prefix is not a match", role: "user", method: http.MethodGet, path: "/GenresX", want: false},
		{name: "studio write denied", role: "user", method: http.MethodPost, path: "/Studios", want: false},
		{name: "display preferences", role: "user", method: http.MethodGet, path: "/DisplayPreferences/u1/client-1", want: true},
		{name: "video stream", role: "user", method: http.MethodHead, path: "/Videos/item-1/stream", want: true},
		{name: "audio stream", role: "user", method: http.MethodGet, path: "/Audio/item-1/stream.mp3", want: true},

		// Playback events a client reports while playing.
		{name: "playing started", role: "user", method: http.MethodPost, path: "/Sessions/Playing", want: true},
		{name: "playing progress", role: "user", method: http.MethodPost, path: "/Sessions/Playing/Progress", want: true},
		{name: "playing stopped", role: "user", method: http.MethodPost, path: "/Sessions/Playing/Stopped", want: true},
		{name: "playing ping", role: "user", method: http.MethodPost, path: "/Sessions/Playing/Ping", want: true},
		{name: "capabilities", role: "user", method: http.MethodPost, path: "/Sessions/Capabilities", want: true},
		{name: "capabilities full", role: "user", method: http.MethodPost, path: "/Sessions/Capabilities/Full", want: true},
		{name: "playing with extra segment", role: "user", method: http.MethodPost, path: "/Sessions/Playing/Progress/Extra", want: false},

		// Casing and the /emby compatibility prefix are normalized.
		{name: "lowercase method and uppercase path", role: "user", method: "get", path: "/ITEMS/item-1", want: true},
		{name: "mixed case user items", role: "user", method: http.MethodGet, path: "/uSeRs/U1/ItEmS", want: true},
		{name: "mixed case denied management", role: "user", method: http.MethodPost, path: "/SYSTEM/Configuration", want: false},
		{name: "mixed case playing event", role: "user", method: http.MethodPost, path: "/sessions/PLAYING/progress", want: true},
		{name: "emby prefix read", role: "user", method: http.MethodGet, path: "/emby/Items/item-1", want: true},
		{name: "emby prefix denied", role: "user", method: http.MethodGet, path: "/emby/System/Info", want: false},

		// Trailing slashes are tolerated; other separators are boundaries.
		{name: "items trailing slash", role: "user", method: http.MethodGet, path: "/Items/", want: true},
		{name: "user items trailing slash", role: "user", method: http.MethodGet, path: "/Users/u1/Items/", want: true},
		{name: "video trailing slash", role: "user", method: http.MethodGet, path: "/Videos/item-1/", want: true},
		{name: "playing trailing slash", role: "user", method: http.MethodPost, path: "/Sessions/Playing/", want: true},
		{name: "system trailing slash still denied", role: "user", method: http.MethodGet, path: "/System/", want: false},
		{name: "repeated slash", role: "user", method: http.MethodGet, path: "/Items//item-1", want: false},
		{name: "dot segment", role: "user", method: http.MethodGet, path: "/Items/./item-1", want: false},
		{name: "traversal segment", role: "user", method: http.MethodGet, path: "/Items/../System/Configuration", want: false},
		{name: "video without item id", role: "user", method: http.MethodGet, path: "/Videos/", want: false},
		{name: "audio without item id", role: "user", method: http.MethodGet, path: "/Audio/", want: false},
		{name: "no segment boundary", role: "user", method: http.MethodGet, path: "/Itemsabc", want: false},
		{name: "singular item is not items", role: "user", method: http.MethodGet, path: "/Item", want: false},

		// A query/fragment never participates in matching.
		{name: "allowed path with query", role: "user", method: http.MethodGet, path: "/Items?Recursive=true", want: true},
		{name: "allowed path with query containing a denied path", role: "user", method: http.MethodGet, path: "/Items?Path=/System/Configuration", want: true},
		{name: "playing with query", role: "user", method: http.MethodPost, path: "/Sessions/Playing?X-Emby-Token=t", want: true},
		{name: "denied path with query", role: "user", method: http.MethodPost, path: "/System/Configuration?api_key=t", want: false},
		{name: "denied create user with query", role: "user", method: http.MethodPost, path: "/Users/New?x=1", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := fallbackAllowedForRole(tc.role, tc.method, tc.path); got != tc.want {
				t.Fatalf("fallbackAllowedForRole(%q, %s, %s) = %v, want %v", tc.role, tc.method, tc.path, got, tc.want)
			}
		})
	}
}

func TestFallbackPolicyHandlerRejectsRegularUser(t *testing.T) {
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/System/Configuration", nil)
	req = req.WithContext(context.WithValue(req.Context(), requestContextKey{}, &RequestContext{
		ProxyUser: &tokenInfo{UserID: "u1", Role: "user"},
	}))
	rr := httptest.NewRecorder()

	app.handleFallbackProxy(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusForbidden)
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if payload["code"] != "FallbackRouteNotAllowed" {
		t.Fatalf("code = %v, want FallbackRouteNotAllowed", payload["code"])
	}
}
