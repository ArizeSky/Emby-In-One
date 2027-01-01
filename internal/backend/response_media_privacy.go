package backend

import "net/http"

// Restricted-viewer media address privacy for the generic response exits.
//
// The dedicated detail, playback and Resume handlers each apply their own
// receipt rules: a locally routed playback URL may survive, an upstream path or
// credential-bearing direct URL never does. The generic JSON exits — the
// compatibility fallback proxy, Similar/ThemeMedia, frozen browse pages, Latest
// and NextUp — used to rebuild only UserData, so an upstream DTO that carried
// MediaSources/Path could still hand a restricted viewer the shared account's
// file layout or a DirectStreamUrl with an upstream api_key (review F-03).
//
// This file is the single media-address rule for those exits. It walks arrays
// and known nested wrappers, removes the upstream media addresses, retains a
// redacted MediaSource Path key for clients that require it, and leaves IDs,
// Container, stream metadata and the per-user UserData rebuild untouched.
// A locally routed playback/subtitle address is NOT kept here: these exits have
// no registration proof for the item (the client negotiates controlled URLs
// through PlaybackInfo / the dedicated detail routes), so the conservative rule
// is to remove the address rather than trust a shape.
//
// It only ever runs for a restricted (non-admin) viewer; admins and anonymous
// callers keep the upstream DTO they already had (see privacyMode).

// sanitizeRestrictedResponseMedia applies the media-address rule to every item
// DTO in an arbitrary decoded JSON payload (array, object envelope or single
// item) for a restricted viewer.
func (a *App) sanitizeRestrictedResponseMedia(r *http.Request, payload any) {
	a.filterListVersions(r, payload)
	if !isUserRestricted(r) {
		return
	}
	sanitizeRestrictedMediaNode(payload)
}

// sanitizeRestrictedItemMedia is the list form for handlers that already hold
// the decoded item maps (frozen pages, Latest, Similar, NextUp).
func (a *App) sanitizeRestrictedItemMedia(r *http.Request, items []map[string]any) {
	if !isUserRestricted(r) {
		return
	}
	for _, item := range items {
		sanitizeRestrictedMediaNode(item)
	}
}

// sanitizeRestrictedMediaNode walks one decoded JSON node. It mutates maps in
// place and only recurses into the wrappers a media DTO can carry, never into
// arbitrary values (a UserData block must be left to the per-user rebuild, and
// unrelated strings cannot contain item DTOs).
func sanitizeRestrictedMediaNode(node any) {
	switch typed := node.(type) {
	case map[string]any:
		sanitizeRestrictedMediaMap(typed)
	case []any:
		for _, entry := range typed {
			sanitizeRestrictedMediaNode(entry)
		}
	case []map[string]any:
		for _, entry := range typed {
			sanitizeRestrictedMediaNode(entry)
		}
	}
}

// sanitizeRestrictedMediaMap applies the rule to one map node.
func sanitizeRestrictedMediaMap(node map[string]any) {
	if len(node) == 0 {
		return
	}
	// An item DTO's own Path names the upstream filesystem layout. MediaSource
	// objects carry an Id too, and their Path is equally an upstream address.
	if _, isDTO := node["Id"].(string); isDTO {
		delete(node, "Path")
	}
	// MediaSources are the item's playable copies: drop their upstream paths,
	// direct/transcoding URLs, and every stream path/DeliveryUrl. An empty
	// virtual id means the receipt policy cannot prove a local route, so every
	// DeliveryUrl is removed (same rule privacyListItemMedia uses).
	if raw, present := node["MediaSources"]; present {
		delete(node, "Path")
		for _, source := range clientMediaSourceMaps(raw) {
			scrubRestrictedMediaSource(source, "")
		}
	}
	// A source-like object (or a detail fragment) can carry MediaStreams
	// directly; scrub them with the same no-proof rule.
	if raw, present := node["MediaStreams"]; present {
		for _, stream := range clientMediaSourceMaps(raw) {
			for _, key := range restrictedMediaStreamFields {
				delete(stream, key)
			}
			delete(stream, "DeliveryUrl")
		}
	}
	// Recurse into every nested object/array value. Media DTOs travel in many
	// wrapper shapes: Items, MediaSources, Parts, MediaSource and MediaStreams,
	// but also the ThemeMedia envelope the same upstream source nests under
	// ThemeVideosResult / ThemeSongsResult / SoundtrackSongsResult (see
	// filterServerPayloadItems in parental_read.go). Enumerating wrappers is
	// exactly how the theme envelope stayed unscrubbed (COMPLETION-REVIEW §6),
	// so the rule is applied at every reachable node instead. The decoded body is
	// a JSON tree, so this walk terminates; UserData and other per-user blocks
	// carry no Path/MediaSources and are left to the per-user rebuild.
	for _, child := range node {
		sanitizeRestrictedMediaNode(child)
	}
	// A MediaSource carries an Id of its own, so the recursive item-DTO rule
	// above also treats it as a DTO and removes its Path. Restore the redacted
	// required key after the walk; the upstream address itself was already
	// destroyed by scrubRestrictedMediaSource and is never restored.
	if raw, present := node["MediaSources"]; present {
		for _, source := range clientMediaSourceMaps(raw) {
			if _, hasPath := source["Path"]; !hasPath {
				redactMediaSourcePath(source)
			}
		}
	}
}

// writeUpstreamReadFailure answers a failed upstream read with a stable 502 body
// instead of repeating the raw error. An *upstreamResponseError carries the
// upstream request path and the first 512 bytes of that upstream's error body;
// those details belong in the redacted diagnostic log, never in a response to an
// arbitrary authenticated user (review F-04).
func (a *App) writeUpstreamReadFailure(w http.ResponseWriter, _ *http.Request, err error) {
	if a.Logger != nil && err != nil {
		a.Logger.Warnf("upstream read failed: %s", redactURLInError(err))
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"message": "Upstream request failed",
		"kind":    "upstream-unavailable",
	})
}
