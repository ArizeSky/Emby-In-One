package backend

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// timelineResourceManifest rewrites a two-segment VOD playlist through the real
// authenticated manifest path, so the media-segment URLs it returns are exactly
// the write-side input of the position cache. A non-empty attempt selects the
// strict ingress (/eio/playback/v1/{attempt}/Videos/{item}/eio-resource/{id});
// an empty attempt selects the non-strict /Videos/{item}/eio-resource/{id} form.
func timelineResourceManifest(t *testing.T, attempt, session string) (manifest, item string) {
	t.Helper()
	const itemID = "virtual-item"
	const playlist = "#EXTM3U\n#EXTINF:3,\n0.mp4\n#EXTINF:3,\n1.mp4\n#EXT-X-ENDLIST\n"
	app := &App{StreamResources: newStreamResourceStore()}
	manifest, err := app.RewriteM3U8ForItemWithResources(playlist, "https://upstream.example/Videos/original/video/main.m3u8", "proxy-token", resourceRewriteContext{
		UserID:          "local-user",
		VirtualItemID:   itemID,
		ServerID:        "upstream-1",
		OriginalID:      "original",
		TimelineSession: session,
		AttemptID:       attempt,
		Capability:      "playback-capability",
	})
	if err != nil {
		t.Fatalf("rewrite manifest: %v", err)
	}
	return manifest, itemID
}

// mediaSegmentLines returns the playlist lines that name a media segment.
func mediaSegmentLines(manifest string) []string {
	var lines []string
	for _, line := range strings.Split(manifest, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// segmentResourceHandle checks the rewritten segment line has the expected
// prefix and returns its opaque resource handle.
func segmentResourceHandle(t *testing.T, line, prefix string) string {
	t.Helper()
	parsed, err := url.Parse(line)
	if err != nil {
		t.Fatalf("parse segment %q: %v", line, err)
	}
	if !strings.HasPrefix(parsed.Path, prefix) {
		t.Fatalf("segment %q does not start with %q", line, prefix)
	}
	handle := strings.TrimPrefix(parsed.Path, prefix)
	if handle == "" || strings.Contains(handle, "/") {
		t.Fatalf("segment %q has an unexpected resource handle %q", line, handle)
	}
	return handle
}

// TestHLSSegmentStrictPlaybackTimelinePositions is the P1-2 regression. The strict
// ingress writes the position table from a manifest whose segments are addressed
// as /eio/playback/v1/{attempt}/Videos/{item}/eio-resource/{id}, while the segment
// request looks the position up as "eio-resource/{id}". The write key must reduce
// to exactly that query key, or rewriteFMP4Timeline never runs.
func TestHLSSegmentStrictPlaybackTimelinePositions(t *testing.T) {
	const attempt = "0f3c2a9b7d1e4c56"
	const session = "strict-timeline-positions"
	manifest, item := timelineResourceManifest(t, attempt, session)
	lines := mediaSegmentLines(manifest)
	if len(lines) != 2 {
		t.Fatalf("rewritten manifest has %d media segments, want 2: %q", len(lines), manifest)
	}
	prefix := "/eio/playback/v1/" + attempt + "/Videos/" + item + "/eio-resource/"
	handle := segmentResourceHandle(t, lines[1], prefix)
	// This is the key the resource request side passes to hlsSegmentStartPosition.
	query := "eio-resource/" + handle

	storeHLSSegmentPositions(session, "", manifest)

	if position, ok := hlsSegmentStartPosition(session, query); !ok || position != 3 {
		t.Fatalf("strict segment position = %v (%v), want 3; write key = %q, query key = %q",
			position, ok, hlsSegmentPath(lines[1], ""), hlsSegmentPath(query, ""))
	}
	if writeKey := hlsSegmentPath(lines[1], ""); writeKey != hlsSegmentPath(query, "") {
		t.Fatalf("write key %q != query key %q", writeKey, hlsSegmentPath(query, ""))
	}

	// The position cache exists to feed rewriteFMP4Timeline: a zero-based fMP4
	// segment must be shifted to its playlist position under the strict path too.
	segment := testSegment(0, 0)
	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{},
		Body:          io.NopCloser(bytes.NewReader(segment)),
		ContentLength: int64(len(segment)),
	}
	body, rewritten, err := rewriteHLSSegmentBody(httptest.NewRequest(http.MethodGet, "/", nil), resp, session, query, "/Videos/original/video/1.mp4")
	if err != nil {
		t.Fatalf("rewrite segment: %v", err)
	}
	if !rewritten {
		t.Fatalf("strict segment was not rewritten: position lookup %q missed", query)
	}
	if got := tfdtValueAt(t, body, 1); got != 3*12800 {
		t.Fatalf("strict segment video tfdt = %d, want %d", got, 3*12800)
	}
}

// The non-strict resource form has no attempt prefix and must keep resolving to
// the same key and position it did before the strict-prefix fix.
func TestHLSSegmentNonStrictTimelinePositionsUnchanged(t *testing.T) {
	const session = "non-strict-timeline-positions"
	manifest, item := timelineResourceManifest(t, "", session)
	lines := mediaSegmentLines(manifest)
	if len(lines) != 2 {
		t.Fatalf("rewritten manifest has %d media segments, want 2: %q", len(lines), manifest)
	}
	prefix := "/Videos/" + item + "/eio-resource/"
	handle := segmentResourceHandle(t, lines[1], prefix)

	storeHLSSegmentPositions(session, "", manifest)

	if position, ok := hlsSegmentStartPosition(session, "eio-resource/"+handle); !ok || position != 3 {
		t.Fatalf("non-strict segment position = %v (%v), want 3", position, ok)
	}
}

// TestHLSSegmentPathStrictPlaybackPrefixShapes pins the key derivation itself:
// the attempt prefix is dropped exactly once and only for a well-formed strict
// segment path, so a malformed path is never mistaken for a resource lookup key.
func TestHLSSegmentPathStrictPlaybackPrefixShapes(t *testing.T) {
	const item = "virtual-item"
	const attempt = "0f3c2a9b7d1e4c56"
	wellFormed := []struct{ name, segment, query string }{
		{"strict video", "/eio/playback/v1/" + attempt + "/Videos/" + item + "/eio-resource/1a", "eio-resource/1a"},
		{"strict audio", "/eio/playback/v1/" + attempt + "/Audio/" + item + "/eio-resource/1b", "eio-resource/1b"},
		{"strict with capability query", "/eio/playback/v1/" + attempt + "/Videos/" + item + "/eio-resource/1c?api_key=playback-capability", "eio-resource/1c"},
		{"non-strict video", "/Videos/" + item + "/eio-resource/1d", "eio-resource/1d"},
		{"non-strict audio", "/Audio/" + item + "/eio-resource/1e", "eio-resource/1e"},
	}
	for i, tc := range wellFormed {
		t.Run(tc.name, func(t *testing.T) {
			session := fmt.Sprintf("path-shapes-%d", i)
			storeHLSSegmentPositions(session, "", "#EXTM3U\n#EXTINF:3,\n"+tc.segment+"\n#EXT-X-ENDLIST\n")
			if got := hlsSegmentPath(tc.segment, ""); got != tc.query {
				t.Fatalf("write key %q, want %q", got, tc.query)
			}
			if position, ok := hlsSegmentStartPosition(session, tc.query); !ok || position != 0 {
				t.Fatalf("position = %v (%v), want 0", position, ok)
			}
		})
	}

	// Malformed strict shapes must keep a key that cannot collide with a
	// resource lookup, and must not be stripped twice.
	malformed := []struct{ name, segment string }{
		{"empty attempt id", "/eio/playback/v1//Videos/" + item + "/eio-resource/2a"},
		{"attempt id missing", "/eio/playback/v1/Videos/" + item + "/eio-resource/2b"},
		{"extra segment after attempt", "/eio/playback/v1/" + attempt + "/extra/Videos/" + item + "/eio-resource/2c"},
		{"nested ingress prefix", "/eio/playback/v1/" + attempt + "/eio/playback/v1/other/Videos/" + item + "/eio-resource/2d"},
		{"attempt prefix only", "/eio/playback/v1/" + attempt + "/eio-resource/2e"},
	}
	for i, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			session := fmt.Sprintf("malformed-shapes-%d", i)
			handle := tc.segment[strings.LastIndex(tc.segment, "/")+1:]
			query := "eio-resource/" + handle
			storeHLSSegmentPositions(session, "", "#EXTM3U\n#EXTINF:3,\n"+tc.segment+"\n#EXT-X-ENDLIST\n")
			if key := hlsSegmentPath(tc.segment, ""); key == query {
				t.Fatalf("malformed path %q collapsed to the resource key %q", tc.segment, key)
			}
			if position, ok := hlsSegmentStartPosition(session, query); ok {
				t.Fatalf("malformed path %q was served as %q (position %v)", tc.segment, query, position)
			}
		})
	}
}
