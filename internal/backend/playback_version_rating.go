package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// A validated MediaSource may advertise another item's address. Its source
// association proves ownership, but the rating belongs to the addressed item.
func versionResourceItem(client *UpstreamClient, original, raw string) string {
	if !client.isSelfURL(raw) {
		return ""
	}
	target, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	parts := stripBuiltInAPIPrefix(stripDirectStreamBasePath(strings.Split(target.EscapedPath(), "/"), client))
	if len(parts) < 4 || (!strings.EqualFold(parts[1], "Videos") && !strings.EqualFold(parts[1], "Audio")) {
		return ""
	}
	id, err := url.PathUnescape(parts[2])
	if err != nil || id == original {
		return ""
	}
	return id
}

func (a *App) checkVersionAddress(r *http.Request, client *UpstreamClient, original, raw string, version mediaSourceVersion) (bool, bool) {
	if raw == "" {
		return true, true
	}
	target, _, ok := resolveDirectStreamResourceURL(raw, client, original, version)
	if !ok {
		// Unbound fields are removed by the URL planner.
		return true, true
	}
	if id := versionResourceItem(client, original, target); id != "" {
		return a.checkInstanceParentalAccess(r, client, id)
	}
	return true, true
}

func (a *App) versionRatingAllowed(r *http.Request, client *UpstreamClient, original string, source map[string]any) (bool, bool) {
	v := mediaSourceVersionOf(source)
	for _, field := range []string{directStreamField, transcodingField} {
		if ok, confirmed := a.checkVersionAddress(r, client, original, playbackStringField(source, field), v); !ok {
			return false, confirmed
		}
	}
	for _, stream := range asItems(source["MediaStreams"]) {
		if ok, confirmed := a.checkVersionAddress(r, client, original, playbackStringField(stream, subtitleDeliveryField), v); !ok {
			return false, confirmed
		}
	}
	return true, true
}

// Filter before the copy can start the fan-out grace timer or receive
// playback capabilities. A pinned version cannot fall back to a sibling.
func (a *App) filterPlaybackVersions(r *http.Request, client *UpstreamClient, original, selected string, payload any) (bool, bool) {
	data, _ := payload.(map[string]any)
	sources := asItems(data["MediaSources"])
	if len(sources) == 0 {
		return true, true
	}
	kept := make([]map[string]any, 0, len(sources))
	confirmed := true
	for _, source := range sources {
		allowed, known := a.versionRatingAllowed(r, client, original, source)
		if allowed {
			kept = append(kept, source)
			continue
		}
		if selected != "" && selected == playbackStringField(source, "Id") {
			return false, known
		}
		confirmed = confirmed && known
	}
	data["MediaSources"] = toAnySlice(kept)
	return len(kept) > 0, confirmed
}
