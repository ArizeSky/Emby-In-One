package backend

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
)

// Passthrough presents only an administrator's client identity. A viewer's UA,
// client name, version, device name and device ID must never reach an upstream.
func administratorIdentityRequest(req *RequestContext) bool {
	return req != nil && req.ProxyUser != nil && req.ProxyUser.Role == "admin"
}

// Clients repeat header identity in queries and JSON. Those copies must
// agree with the shared, configured or frozen identity used for this send.
func (c *UpstreamClient) projectClientIdentity(req *RequestContext) bool {
	return !administratorIdentityRequest(req) || req.Playback != nil || c.Config.SpoofClient == "custom" || c.Config.SpoofClient == "resident"
}

// Login normally keeps an uncaptured server offline. A retained credential
// alone must not allow a request after its administrator identity is lost.
func (c *UpstreamClient) requireOutboundIdentity(req *RequestContext, headers http.Header) error {
	if c.Config.SpoofClient != "passthrough" || req != nil && req.Playback != nil || hasPassthroughIdentity(normalizeCapturedHeaders(headers)) {
		return nil
	}
	return &outboundPreparationError{Status: http.StatusServiceUnavailable, Kind: "no-identity", Message: "upstream client identity unavailable"}
}

// Session and media source IDs are opaque playback references, not client fields.
func outboundClientField(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "client", "clientname", "appname", "applicationname", "x-emby-client", "x-mediabrowser-client":
		return "X-Emby-Client"
	case "appversion", "applicationversion", "x-emby-version", "x-mediabrowser-version", "clientversion", "client-version", "x-emby-client-version", "x-mediabrowser-client-version":
		return "X-Emby-Client-Version"
	case "devicemodel", "device", "devicename", "device-name", "x-emby-device", "x-emby-device-name", "x-mediabrowser-device-name", "x-mediabrowser-device":
		return "X-Emby-Device-Name"
	case "deviceid", "device-id", "x-emby-device-id", "x-mediabrowser-device-id":
		return "X-Emby-Device-Id"
	case "x-emby-language", "x-mediabrowser-language":
		return "X-Emby-Language"
	case "useragent", "user-agent", "x-emby-user-agent":
		return "User-Agent"
	case "authorization", "x-emby-authorization", "x-mediabrowser-authorization":
		return "X-Emby-Authorization"
	case "accept":
		return "Accept"
	case "accept-language":
		return "Accept-Language"
	}
	return ""
}

type outboundClientProjection struct {
	wire    *outboundWireGuard
	headers http.Header
	request *RequestContext
	auth    upstreamAuthSnapshot
}

// Undeclared endpoints can repeat local credentials and the caller's virtual
// user ID too. Do not reinterpret foreign user IDs or opaque media references.
func (p outboundClientProjection) field(key string, value any) (string, bool) {
	if p.wire != nil {
		return p.wire.field(key, value)
	}
	if name := outboundClientField(key); name != "" {
		return p.headers.Get(name), true
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "pushtoken", "pushtokentype", "appid", "iconurl", "appstoreurl", "referer", "origin", "cookie", "x-forwarded-for", "x-real-ip", "accept-encoding":
		return "", true
	}
	if isProxyCredentialQueryKey(key) {
		return "", true
	}
	text, ok := value.(string)
	if !ok || text == "" || p.request == nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "userid", "x-emby-user-id", "x-mediabrowser-user-id":
		if p.auth.UserID != "" && IsCurrentUserAlias(text, p.request, p.auth, p.request.Identifiers) {
			return p.auth.UserID, true
		}
	case "token", "accesstoken", "access_token":
		if text == p.request.ProxyToken || text == p.request.PlaybackCredential {
			return "", true
		}
	}
	return "", false
}

// Replace only supplied identity parameters on the initial API request.
// Rewriting an upstream-issued redirect or resource could invalidate its signature.
func (p outboundClientProjection) projectIdentityQuery(query url.Values) {
	for key, values := range query {
		kept := values[:0]
		for _, value := range values {
			if replacement, ok := p.field(key, value); ok {
				if replacement == "" {
					continue
				}
				value = replacement
			}
			kept = append(kept, value)
		}
		if len(kept) == 0 {
			delete(query, key)
		} else {
			query[key] = kept
		}
	}
}

// Project JSON identity per upstream so a broadcast cannot leak the viewer's
// device or another server's identity. DeviceProfile describes playback capabilities.
func (p outboundClientProjection) projectIdentityBody(body any) any {
	switch raw := body.(type) {
	case *rawRequestBody:
		if raw == nil {
			return body
		}
		return p.projectIdentityBody(*raw)
	case rawRequestBody:
		if !looksLikeJSON(raw.data) || !json.Valid(raw.data) {
			if strings.HasPrefix(strings.ToLower(raw.contentType), "application/x-www-form-urlencoded") {
				fields, _ := url.ParseQuery(string(raw.data))
				p.projectIdentityQuery(fields)
				raw.data = []byte(fields.Encode())
				return raw
			}
			return body
		}
		var data any
		decoder := json.NewDecoder(bytes.NewReader(raw.data))
		decoder.UseNumber()
		if decoder.Decode(&data) == nil {
			if projected, changed := p.rewriteIdentityFields(data); changed {
				raw.data, _ = json.Marshal(projected)
			}
		}
		return raw
	}
	projected, _ := p.rewriteIdentityFields(body)
	return projected
}

// PlaybackInfo fan-out shares large, read-only capability trees. Clone only
// containers on the path to a changed identity field, once per container.
func (p outboundClientProjection) rewriteIdentityFields(data any) (any, bool) {
	switch node := data.(type) {
	case map[string]any:
		var out map[string]any
		for key, value := range node {
			var next any
			var changed bool
			if p.wire == nil && strings.EqualFold(key, "DeviceProfile") {
				next, changed = p.projectDeviceProfile(value)
			} else if replacement, ok := p.field(key, value); ok {
				if replacement != "" {
					if value == replacement {
						continue
					}
					next = replacement
				}
				changed = true
			} else {
				next, changed = p.rewriteIdentityFields(value)
			}
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(node)
			}
			if next == nil {
				delete(out, key)
			} else {
				out[key] = next
			}
		}
		if out != nil {
			return out, true
		}
	case []string:
		return projectIdentitySlice(p, node)
	case []any:
		return projectIdentitySlice(p, node)
	case []map[string]any:
		return projectIdentitySlice(p, node)
	}
	return data, false
}

func projectIdentitySlice[T any](p outboundClientProjection, items []T) (any, bool) {
	var out []T
	for index, item := range items {
		var next any
		var changed bool
		if text, ok := any(item).(string); ok && p.wire != nil {
			if replacement, hit := p.wire.field("array", text); hit {
				changed = true
				if replacement != "" {
					next = replacement
				}
			}
		} else {
			next, changed = p.rewriteIdentityFields(item)
		}
		if changed {
			if out == nil {
				out = make([]T, index, len(items))
				copy(out, items[:index])
			}
			if next != nil {
				out = append(out, next.(T))
			}
		} else if out != nil {
			out = append(out, item)
		}
	}
	if out != nil {
		return out, true
	}
	return items, false
}

// DLNA discovery identifies the physical player. Preserve all capability
// subtrees, including codec conditions whose field names have other meanings.
func (p outboundClientProjection) projectDeviceProfile(value any) (any, bool) {
	profile, _ := value.(map[string]any)
	var out map[string]any
	for key, field := range profile {
		switch strings.ToLower(key) {
		case "name", "id", "userid", "identification", "friendlyname", "modelname", "modelnumber", "serialnumber", "manufacturer", "manufacturerurl", "modelurl", "modeldescription", "uuid":
		default:
			if _, sensitive := p.field(key, field); !sensitive {
				continue
			}
		}
		if out == nil {
			out = maps.Clone(profile)
		}
		delete(out, key)
	}
	if out != nil {
		return out, true
	}
	return value, false
}

// Login often advertises JSON. Media and CDN requests must accept the actual
// representation, while a resident profile keeps its fixed negotiation headers.
func (c *UpstreamClient) applyMediaAccept(headers http.Header) {
	if c.Config.SpoofClient == "passthrough" || c.Config.SpoofClient == "custom" {
		headers.Set("Accept", "*/*")
	}
}
