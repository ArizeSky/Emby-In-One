package backend

import (
	"net/http"
	"net/url"
	"strings"
)

// Local IDs and Eio fields reveal the proxy. Business handlers translate
// filters and sessions first. This final guard also covers new endpoints
// that forget a translation. Administrators use the same local namespace,
// even when their real client identity passes through unchanged.
// It runs after the identity rules, so it judges only what would be sent.
// Only initial API/stream requests enter here, never signed resource URLs
// or an upstream's redirect target.
type outboundWireGuard struct {
	store   *IDStore
	users   localUserSource
	localID string
	client  *UpstreamClient
	request *RequestContext
	auth    upstreamAuthSnapshot
	err     error
	dirty   bool
	logged  bool
}

// Background sends have no request context, and a rebuilt or copied client has
// no request-independent store of its own. The pool supplies it, so neither can
// skip the check silently.
func (c *UpstreamClient) wireGuard(req *RequestContext, auth upstreamAuthSnapshot) *outboundWireGuard {
	g := &outboundWireGuard{client: c, request: req, auth: auth}
	if req != nil && req.Identifiers != nil {
		g.store, _ = req.Identifiers.sources.VirtualIDs.(*IDStore)
		g.users = req.Identifiers.sources.Users
	}
	pool := c.recoveryPool
	if pool == nil {
		pool = c.wirePool
	}
	if pool != nil {
		g.localID = pool.localServerID
		if g.store == nil {
			g.store = pool.ids
		}
	}
	return g
}

func (g *outboundWireGuard) changed(field string) {
	g.dirty = true
	if g.logged || g.client.logger == nil {
		return
	}
	g.logged = true
	g.client.logger.Debugf("Outbound local field filtered: %q", field)
}

func localWirePrefix(id string) bool {
	if len(id) < 7 || !strings.EqualFold(id[:4], "eio_") {
		return false
	}
	id = strings.ToLower(id)
	return strings.HasPrefix(id, "eio_pl_") || strings.HasPrefix(id, "eio_box_") || strings.HasPrefix(id, "eio_pli_") || strings.HasPrefix(id, "eio_play_v1_")
}

func localWireField(key string) bool {
	return len(key) >= 3 && strings.EqualFold(key[:3], "eio")
}

// Length is only a cheap prefilter. Native Emby IDs have the same shape,
// so only an exact store hit authorizes translation or removal.
func wireID(store *IDStore, server, value string) (string, bool) {
	if localWirePrefix(value) {
		return "", true
	}
	if len(value) != 32 || store == nil {
		return value, false
	}
	resolved := store.ResolveVirtualID(value)
	if resolved == nil {
		return value, false
	}
	if resolved.ServerID == server {
		return resolved.OriginalID, true
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == server {
			return other.OriginalID, true
		}
	}
	return "", true
}

// rewriteWireList applies each to every ID of a comma or pipe separated value.
// A value without a hit is returned byte for byte.
func rewriteWireList(value string, each func(string) (string, bool)) (string, bool) {
	var out strings.Builder
	changed := false
	separator := byte(0)
	for rest := value; ; {
		part, end := rest, strings.IndexAny(rest, ",|")
		if end >= 0 {
			part = rest[:end]
		}
		if id := strings.TrimSpace(part); id != "" {
			if replacement, hit := each(id); hit {
				part, changed = replacement, true
			}
			if part != "" {
				if out.Len() > 0 {
					out.WriteByte(separator)
				}
				out.WriteString(part)
			}
		}
		if end < 0 {
			break
		}
		separator, rest = rest[end], rest[end+1:]
	}
	if !changed {
		return value, false
	}
	return out.String(), true
}

func (g *outboundWireGuard) reject(err error) (string, bool) {
	if g.err == nil {
		g.err = err
	}
	return "", true
}

func (g *outboundWireGuard) id(key, value string) (string, bool) {
	if value == g.auth.UserID {
		return value, false
	}
	if req := g.request; req != nil {
		if value == req.ProxyToken || value == req.PlaybackCredential || req.Playback != nil && value == req.Playback.AttemptID {
			return "", true
		}
		if IsCurrentUserAlias(value, req, g.auth, req.Identifiers) {
			if g.auth.UserID == "" {
				return g.reject(newMissingAuthStateError(key))
			}
			return g.auth.UserID, true
		}
	}
	if len(value) == 32 {
		// Another local account has no upstream counterpart. Substituting the
		// shared account would act on the wrong user, so refuse the request.
		// IDs outside the local store may be the upstream's own and pass through.
		if g.users != nil && g.users.ContainsUserID(value) {
			return g.reject(newClientInputPreparationError("other-local-user", key))
		}
		if value == g.localID {
			return "", true
		}
	}
	return wireID(g.store, g.client.ID, value)
}

func (g *outboundWireGuard) field(key string, value any) (string, bool) {
	if localWireField(key) {
		g.changed(key)
		return "", true
	}
	text, ok := value.(string)
	if !ok || text == "" {
		return "", false
	}
	// A configured server ID can be any short text. Match it only in its field.
	if text == g.localID && strings.EqualFold(key, "ServerId") {
		g.changed(key)
		return "", true
	}
	replacement, hit := rewriteWireList(text, func(id string) (string, bool) { return g.id(key, id) })
	if hit {
		g.changed(key)
		return replacement, true
	}
	// Login session IDs are random and never registered. Upstream sessions
	// reach a client only through a mapping, so an unmapped one is local.
	if strings.EqualFold(key, "SessionId") && g.store != nil && g.store.existingVirtualID(text, g.client.ID) == "" {
		g.changed(key)
		return "", true
	}
	return "", false
}

func (g *outboundWireGuard) prepare(target *url.URL, headers http.Header, body any) (any, error) {
	for part := range strings.SplitSeq(target.Path, "/") {
		if part == "" {
			continue
		}
		if _, local := rewriteWireList(part, func(id string) (string, bool) { return g.id("path", id) }); local {
			g.changed("path")
			g.reject(newClientInputPreparationError("local-id-in-path", "path"))
			return nil, g.err
		}
	}
	for key := range headers {
		if len(key) >= 6 && strings.EqualFold(key[:6], "X-EIO-") {
			delete(headers, key)
			g.changed(key)
		}
	}
	projection := outboundClientProjection{wire: g}
	query := target.Query()
	projection.projectIdentityQuery(query)
	if g.dirty {
		target.RawQuery = query.Encode()
	}
	if text, ok := body.(string); ok { // a JSON root without any field name
		if replacement, hit := g.field("body", text); hit {
			body = replacement
		}
	} else {
		body = projection.projectIdentityBody(body)
	}
	if g.err != nil {
		return nil, g.err
	}
	return body, nil
}
