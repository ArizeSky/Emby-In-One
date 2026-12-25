package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// Keep upstream resource URLs out of browser-facing query rewriting. In
// particular a subtitle or transcode signature belongs to its original URL, not
// to a virtual-ID path with a playback capability spliced into it.
type playbackResourceField struct {
	target     map[string]any
	key        string
	plan       playbackDirectStream
	attempt    string
	capability string
}

func (a *App) captureStrictPlaybackFields(r *http.Request, source map[string]any, client *UpstreamClient, original string) error {
	req := requestContextFrom(r.Context())
	if req == nil || req.PlaybackNegotiation == nil {
		return nil
	}
	version := mediaSourceVersionOf(source)
	// capture reports whether the field is absent or bound.
	capture := func(target map[string]any, key string) bool {
		raw := playbackStringField(target, key)
		if raw == "" {
			return true
		}
		plan := planPlaybackDirectStream(source, raw, client, original, version)
		if plan.resourceURL == "" {
			delete(target, key)
			a.logDroppedPlaybackField(r, client, original, key, raw, version)
			return false
		}
		req.PlaybackNegotiation.fields = append(req.PlaybackNegotiation.fields, playbackResourceField{target: target, key: key, plan: plan, attempt: playbackStringField(source, "EioAttemptId"), capability: playbackStringField(source, "EioPlaybackToken")})
		return true
	}
	// TranscodingUrl and DeliveryUrl are the same kind of client-visible resource
	// DTO address as Path/DirectStreamUrl: planPlaybackDirectStream validates the
	// exact upstream target through the single client-URL decision. A URL that
	// cannot be bound to this item or this version of it on this upstream is
	// never emitted or guessed: that one field is removed and the media itself
	// stays playable. Only a source with no other way to play is refused.
	if !capture(source, "TranscodingUrl") && source["SupportsDirectPlay"] == false && source["SupportsDirectStream"] == false {
		return hopQueryError("playback-unbound-url")
	}
	for _, stream := range asItems(map[string]any{"Items": source["MediaStreams"]}) {
		capture(stream, "DeliveryUrl")
	}
	return nil
}

func (a *App) logDroppedPlaybackField(r *http.Request, client *UpstreamClient, original, field, raw string, version mediaSourceVersion) {
	if a.Logger == nil || client == nil {
		return
	}
	a.Logger.Warnf("playback_field_dropped trace=%s server=%s original=%s field=%s reason=playback-unbound-url address=%s shape=%s", playbackTraceID(r), client.ID, original, field, describeUnboundPlaybackURL(raw, original), describeAddressShape(raw, original, version))
}

// describeUnboundPlaybackURL classifies a refused address for the log. It never
// repeats a host, an identifier, a credential or a query.
func describeUnboundPlaybackURL(raw, original string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "unparsable"
	}
	parts := strings.Split(strings.ToLower(parsed.Path), "/")
	for index, part := range parts {
		if part != "videos" && part != "audio" {
			continue
		}
		if index+1 < len(parts) && parts[index+1] == strings.ToLower(original) {
			if parsed.Host != "" {
				return "other-origin"
			}
			return "unexpected-path"
		}
		if index+1 < len(parts) {
			kind := "other-item"
			if parsed.Host != "" {
				kind = "other-item-absolute"
			}
			return kind + " item_id=" + describeItemIDShape(parts[index+1])
		}
		return "unexpected-path"
	}
	return "not-a-stream-route"
}

// refusePlaybackInfo answers a preparation error and records its kind: the
// client only shows the message, which is the same for many different causes.
func (a *App) refusePlaybackInfo(w http.ResponseWriter, r *http.Request, server, original string, err error) bool {
	prep, ok := asPreparationError(err)
	if !ok {
		return false
	}
	if a.Logger != nil {
		a.Logger.Warnf("playback_refused trace=%s server=%s original=%s kind=%s field=%s", playbackTraceID(r), server, original, prep.Kind, prep.Field)
	}
	return writePreparationError(w, err)
}

func (a *App) registerStrictPlaybackFields(r *http.Request, sources []map[string]any) error {
	req := requestContextFrom(r.Context())
	n := req.PlaybackNegotiation
	used := map[string]bool{}
	for _, source := range sources {
		used[playbackStringField(source, "EioAttemptId")] = true
	}
	fields := []playbackResourceField{}
	entries := []streamResourceEntry{}
	for _, field := range n.fields {
		if !used[field.attempt] {
			continue
		}
		fields = append(fields, field)
		entries = append(entries, streamResourceEntry{UserID: streamResourceUserID(req), VirtualItemID: r.PathValue("itemId"), ServerID: field.plan.serverID, OriginalID: field.plan.originalID, DeclaredVersionID: field.plan.versionID, ResourceURL: field.plan.resourceURL, AttemptID: field.attempt, TimelineSession: field.plan.serverID + "\x00" + r.PathValue("itemId") + "\x00" + field.attempt, Provenance: field.plan.provenance.withKnownPrivate(req.ProxyToken, field.capability)})
	}
	if len(entries) == 0 {
		return nil
	}
	handles, ok := a.StreamResources.registerAll(entries)
	if !ok {
		return strictPlaybackPreparationError(ErrPlaybackIdentityCapacity)
	}
	for index, field := range fields {
		// strictPlaybackURL is subsequently applied once by the commit phase.
		field.target[field.key] = streamResourceClientURL(field.plan.routeRoot, r.PathValue("itemId"), handles[index], field.plan.container, field.capability)
	}
	return nil
}
