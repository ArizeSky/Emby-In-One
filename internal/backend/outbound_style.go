package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// This file is the last step before the network: it decides how a request is
// written, never whose identity it carries. The values come from the headers the
// identity rules and outboundWireGuard have already approved, plus this
// upstream's own token and user ID.

type outboundKind int

const (
	outboundProbe outboundKind = iota // also the default: reveals nothing
	outboundAPI
	outboundLogin
	outboundReport
	outboundImage
	outboundVideo
)

// outboundStyle travels in the request context, so every redirect hop of one
// request keeps its category.
type outboundStyle struct {
	kind   outboundKind
	userID string
	// userInPath reports a /Users/{id} route, whose UserId query is redundant.
	userInPath bool
	// issued marks a URL the upstream itself handed out. Its query may be signed
	// and is sent as it came.
	issued bool
	// added records the query fields of the first hop. An upstream that echoes
	// them into a Location for another host must not make us disclose them there.
	added []outboundQueryField
}

type outboundQueryField struct{ name, value string }

type outboundStyleKey struct{}

func withOutboundStyle(ctx context.Context, style *outboundStyle) context.Context {
	return context.WithValue(ctx, outboundStyleKey{}, style)
}

func outboundStyleFrom(ctx context.Context) *outboundStyle {
	style, _ := ctx.Value(outboundStyleKey{}).(*outboundStyle)
	return style
}

// withIssuedOutboundStyle keeps a category the caller chose and otherwise reads
// it from the URL.
func withIssuedOutboundStyle(ctx context.Context, path string) context.Context {
	if outboundStyleFrom(ctx) != nil {
		return ctx
	}
	kind := outboundVideo
	if strings.Contains(strings.ToLower(path), "/images/") {
		kind = outboundImage
	}
	return withOutboundStyle(ctx, &outboundStyle{kind: kind, issued: true})
}

// newOutboundStyle classifies one initial request by its business path.
func newOutboundStyle(path, method string, stream bool, mode outboundAuthMode, userID string) *outboundStyle {
	segment, inPath := userIDPathSegment(path)
	return &outboundStyle{
		kind:       outboundKindFor(path, method, stream, mode),
		userID:     userID,
		userInPath: inPath && !isStaticUserRoute(segment),
	}
}

func outboundKindFor(path, method string, stream bool, mode outboundAuthMode) outboundKind {
	path = strings.ToLower(path)
	read := method == http.MethodGet || method == http.MethodHead
	switch {
	case mode == authModePasswordLogin:
		return outboundLogin
	case path == "/system/info/public":
		return outboundProbe
	case path == "/sessions/playing" || strings.HasPrefix(path, "/sessions/playing/"):
		return outboundReport
	case read && strings.Contains(path, "/images/"):
		return outboundImage
	case stream || read && mediaFilePath(path):
		return outboundVideo
	}
	return outboundAPI
}

// mediaFilePath recognizes media read through the generic fallback. JSON routes
// such as /Videos/{id}/AdditionalParts share the prefix but belong to the API.
func mediaFilePath(path string) bool {
	leaf := path[strings.LastIndexByte(path, '/')+1:]
	if strings.HasPrefix(path, "/items/") {
		return leaf == "download" || leaf == "file"
	}
	return isMediaFetchPath(path) && (strings.Contains(leaf, ".") || leaf == "stream" || leaf == "universal" || leaf == "original")
}

var outboundIdentityFields = []string{"X-Emby-Client", "X-Emby-Device-Name", "X-Emby-Device-Id", "X-Emby-Client-Version", "X-Emby-Language"}

func isOutboundIdentityField(name string) bool {
	return strings.EqualFold(name, "X-Emby-Authorization") ||
		slices.ContainsFunc(outboundIdentityFields, func(field string) bool { return strings.EqualFold(field, name) })
}

// outboundConditionalHeaders are the only headers outside the style that a
// request may keep: dropping them would change what the upstream answers.
var outboundConditionalHeaders = []string{"If-Range", "If-None-Match", "If-Modified-Since", "If-Match"}

// styleOutboundRequest returns the request to put on the wire. req is unchanged.
func styleOutboundRequest(req *http.Request) (*http.Request, outboundKind) {
	style := outboundStyleFrom(req.Context())
	if style == nil {
		style = &outboundStyle{}
	}
	wire := req.WithContext(req.Context())
	target := *req.URL
	wire.URL = &target
	wire.Header = make(http.Header, 16)
	wire.Close = req.Close || req.Body != nil && req.Body != http.NoBody && req.ContentLength <= 0

	source := req.Header
	keep := func(names ...string) {
		for _, name := range names {
			if value := source.Get(name); value != "" {
				wire.Header[name] = []string{value}
			}
		}
	}
	// Present but empty keeps net/http from adding its own User-Agent.
	wire.Header["User-Agent"] = []string{source.Get("User-Agent")}
	keep("Range")
	keep(outboundConditionalHeaders...)
	if req.Body != nil && req.Body != http.NoBody {
		keep("Content-Type")
	}
	if style.kind != outboundReport {
		wire.Header.Set("Accept", "*/*")
	}
	switch {
	case style.kind == outboundReport:
		wire.Header.Set("Accept-Encoding", reportAcceptEncoding)
	case style.kind == outboundVideo || req.Method == http.MethodHead || source.Get("Range") != "":
		wire.Header.Set("Accept-Encoding", mediaAcceptEncoding)
	default:
		wire.Header.Set("Accept-Encoding", apiAcceptEncoding)
	}

	first := !style.issued && req.Response == nil
	if first && (style.kind == outboundImage || style.kind == outboundVideo) {
		// Media URLs carry api_key only, even when the calling client repeated its
		// identity in the query.
		target.RawQuery = filterRawQuery(target.RawQuery, func(name, _ string) bool { return !isOutboundIdentityField(name) })
	}
	// The hop policy already removed identity and token from a request to any
	// foreign host, so their absence here means: public headers only.
	trusted := source.Get("X-Emby-Authorization") != "" || source.Get("X-Emby-Token") != ""
	if !trusted {
		if !first {
			target.RawQuery = withoutAddedFields(target.RawQuery, style.added)
		}
		return wire, style.kind
	}

	switch style.kind {
	case outboundProbe:
	case outboundImage:
		// The token normally travels as api_key. A redirect target that carries
		// none would be refused without this header.
		if !hasCredentialQuery(target.RawQuery) {
			keep("X-Emby-Token")
		}
	case outboundVideo:
		keep("X-Emby-Authorization", "X-Emby-Token")
		keep(outboundIdentityFields...)
		// Never sent to a foreign host: a radio server would answer by mixing
		// metadata into the audio, which the player does not expect.
		wire.Header.Set("Icy-Metadata", "1")
		if token := source.Get("X-Emby-Token"); first && token != "" && !hasCredentialQuery(target.RawQuery) {
			target.RawQuery = appendQueryFields(target.RawQuery, []outboundQueryField{{"api_key", token}})
		}
	case outboundReport:
		keep("X-Emby-Authorization", "X-Emby-Token")
		keep(outboundIdentityFields...)
	default:
		keep("X-Emby-Authorization", "X-Emby-Token")
	}
	if first && (style.kind == outboundAPI || style.kind == outboundLogin || style.kind == outboundReport) {
		style.added = style.queryFields(source, target)
		target.RawQuery = appendQueryFields(withoutStyledFields(target.RawQuery, style), style.added)
	}
	return wire, style.kind
}

func (s *outboundStyle) queryFields(source http.Header, target url.URL) []outboundQueryField {
	var fields []outboundQueryField
	if s.kind == outboundReport {
		if source.Get("Content-Type") == reportContentType && !target.Query().Has("reqformat") {
			fields = append(fields, outboundQueryField{"reqformat", "json"})
		}
		if s.userID != "" {
			fields = append(fields, outboundQueryField{"UserId", s.userID})
		}
	}
	names := append([]string{"X-Emby-Authorization"}, outboundIdentityFields...)
	if s.kind != outboundLogin {
		names = append(names, "X-Emby-Token")
	}
	for _, name := range names {
		if value := source.Get(name); value != "" {
			fields = append(fields, outboundQueryField{name, value})
		}
	}
	return fields
}

// withoutStyledFields drops the copies a client sent of fields that are about to
// be written, and a UserId that only repeats the user in the path.
func withoutStyledFields(raw string, style *outboundStyle) string {
	return filterRawQuery(raw, func(name, value string) bool {
		if isProxyCredentialQueryKey(name) || isOutboundIdentityField(name) {
			return false
		}
		if strings.EqualFold(name, "UserId") && style.userID != "" && value == style.userID {
			return style.kind != outboundReport && !style.userInPath
		}
		return true
	})
}

func withoutAddedFields(raw string, added []outboundQueryField) string {
	if len(added) == 0 {
		return raw
	}
	return filterRawQuery(raw, func(name, value string) bool {
		return !slices.ContainsFunc(added, func(field outboundQueryField) bool {
			return field.name != "reqformat" && strings.EqualFold(field.name, name) && field.value == value
		})
	})
}

// filterRawQuery keeps every retained field byte for byte.
func filterRawQuery(raw string, keep func(name, value string) bool) string {
	if raw == "" {
		return raw
	}
	fields := strings.Split(raw, "&")
	return strings.Join(slices.DeleteFunc(fields, func(field string) bool {
		name, value, _ := strings.Cut(field, "=")
		name, nameErr := url.QueryUnescape(name)
		value, valueErr := url.QueryUnescape(value)
		return nameErr == nil && valueErr == nil && !keep(name, value)
	}), "&")
}

func hasCredentialQuery(raw string) bool {
	return filterRawQuery(raw, func(name, _ string) bool { return !isProxyCredentialQueryKey(name) }) != raw
}

func appendQueryFields(raw string, fields []outboundQueryField) string {
	// url.Values.Encode writes a space as "+"; HTTP clients write %20.
	parts := make([]string, 0, len(fields)+1)
	if raw != "" {
		parts = append(parts, strings.ReplaceAll(raw, "+", "%20"))
	}
	for _, field := range fields {
		parts = append(parts, field.name+"="+strings.ReplaceAll(url.QueryEscape(field.value), "+", "%20"))
	}
	return strings.Join(parts, "&")
}

const reportContentType = "text/plain"

var (
	loginBodyOrder  = []string{"Username", "Password", "Pw"}
	reportBodyOrder = []string{
		"EventName", "VolumeLevel", "IsMuted", "IsPaused", "RepeatMode", "SubtitleOffset", "PlaybackRate",
		"MaxStreamingBitrate", "PositionTicks", "PlaybackStartTimeTicks", "SubtitleStreamIndex", "AudioStreamIndex",
		"PlayMethod", "PlaySessionId", "MediaSourceId", "CanSeek", "ItemId", "PlaylistIndex", "PlaylistLength", "Shuffle",
	}
)

// encodeOutboundBody serializes a prepared body and settles its Content-Type in
// headers. It runs before the request exists so that a redirect replays exactly
// the same bytes.
func encodeOutboundBody(kind outboundKind, body any, headers http.Header) ([]byte, error) {
	if raw, ok := body.(*rawRequestBody); ok {
		if raw == nil {
			return nil, nil
		}
		body = *raw
	}
	if body == nil {
		return nil, nil
	}
	contentType := "application/json"
	data := []byte(nil)
	if raw, ok := body.(rawRequestBody); ok {
		data, contentType = raw.data, raw.contentType
	} else {
		var err error
		if data, err = marshalJSON(body); err != nil {
			return nil, err
		}
	}
	switch kind {
	case outboundLogin:
		data, _ = orderJSONObject(data, loginBodyOrder)
	case outboundReport:
		ordered, isObject := orderJSONObject(data, reportBodyOrder)
		if isObject {
			data = ordered
			headers.Set("Content-Type", reportContentType)
		}
	}
	if contentType != "" && headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", contentType)
	}
	return data, nil
}

// marshalJSON leaves <, > and & alone: escaping them is a habit of Go's encoder.
func marshalJSON(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// orderJSONObject writes the known keys first and the others after them. Values
// stay byte for byte; anything but an object is returned unchanged.
func orderJSONObject(data []byte, order []string) ([]byte, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return data, false
	}
	rank := func(key string) int {
		if at := slices.Index(order, key); at >= 0 {
			return at
		}
		return len(order)
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if by := rank(a) - rank(b); by != 0 {
			return by
		}
		return strings.Compare(a, b)
	})
	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := marshalJSON(key)
		if err != nil {
			return data, false
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(object[key])
	}
	out.WriteByte('}')
	return out.Bytes(), true
}
