package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- store unit tests -------------------------------------------------------

func newTestHandoffIssueRequest(attemptID string) playbackHandoffIssueRequest {
	return playbackHandoffIssueRequest{
		Owner:          newPlaybackIdentityOwner("user-a", "local-session"),
		ParentToken:    "local-session",
		UserID:         "user-a",
		ServerID:       "server-a",
		VirtualItemID:  "item-a",
		OriginalItemID: "original-a",
		SourceID:       "source-a",
		AttemptID:      attemptID,
		Filename:       "video.mp4",
		ResourceURL:    "http://upstream.invalid/Videos/original-a/stream.mp4?api_key=upstream-token",
	}
}

func TestPlaybackHandoffStoreTicketLifecycle(t *testing.T) {
	now := time.Unix(1000, 0)
	store := newPlaybackHandoffStoreWithClock(func() time.Time { return now })
	ticket, err := store.issue(newTestHandoffIssueRequest("attempt-a"))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !isPlaybackHandoffToken(ticket.Token) || !strings.HasPrefix(ticket.Token, "eio_handoff_v1_") {
		t.Fatalf("ticket shape invalid: %q", ticket.Token)
	}
	if ticket.Filename != "video.mp4" || !validPlaybackHandoffID(ticket.HandoffID) {
		t.Fatalf("ticket route identity invalid: %#v", ticket)
	}

	// The ticket only matches its own id and filename.
	if _, err := store.lookup(ticket.HandoffID, "video.mkv", ticket.Token); !errors.Is(err, ErrHandoffTicketInvalid) {
		t.Fatalf("a filename swap resolved: %v", err)
	}
	other := ticket.Token[:len(ticket.Token)-2] + "zz"
	if other == ticket.Token {
		t.Fatal("test token mutation failed")
	}
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, other); !errors.Is(err, ErrHandoffTicketInvalid) {
		t.Fatalf("a token swap resolved: %v", err)
	}
	entry, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if entry.attemptID != "attempt-a" || entry.sourceID != "source-a" || entry.parentToken != "local-session" {
		t.Fatalf("entry lost its frozen identity: %#v", entry)
	}

	// A pending ticket expires after the two-minute window and stays
	// identifiable for the tombstone window as an explicit "expired" (410).
	now = now.Add(playbackHandoffPendingTTL + time.Second)
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token); !errors.Is(err, ErrHandoffTicketExpired) {
		t.Fatalf("an expired pending ticket was not reported expired: %v", err)
	}
	reclaimed := store.cleanup()
	if len(reclaimed) != 1 || reclaimed[0].AttemptID != "attempt-a" {
		t.Fatalf("cleanup did not reclaim the expired attempt: %#v", reclaimed)
	}
	if again := store.cleanup(); len(again) != 0 {
		t.Fatalf("cleanup reported the same attempt twice: %#v", again)
	}
	now = now.Add(playbackHandoffTombstoneTTL + time.Second)
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token); !errors.Is(err, ErrHandoffTicketInvalid) {
		t.Fatalf("a pruned ticket was still recognizable: %v", err)
	}

	// One link allows several parallel range reads, but only a bounded number.
	now = time.Unix(1000, 0)
	parallel, err := store.issue(newTestHandoffIssueRequest("attempt-parallel"))
	if err != nil {
		t.Fatal(err)
	}
	var leases []*playbackHandoffLease
	for index := 0; index < playbackHandoffMaxLeasesPerTicket; index++ {
		lease, err := store.lease(parallel.HandoffID, parallel.Filename, parallel.Token)
		if err != nil {
			t.Fatalf("parallel lease %d: %v", index, err)
		}
		leases = append(leases, lease)
	}
	if _, err := store.lease(parallel.HandoffID, parallel.Filename, parallel.Token); !errors.Is(err, ErrHandoffTicketBusy) {
		t.Fatalf("the per-ticket read limit was not enforced: %v", err)
	}
	for _, lease := range leases {
		lease.Release()
	}
}

func TestPlaybackHandoffStoreActivationAndAbsoluteDeadline(t *testing.T) {
	now := time.Unix(2000, 0)
	store := newPlaybackHandoffStoreWithClock(func() time.Time { return now })
	ticket, err := store.issue(newTestHandoffIssueRequest("attempt-a"))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.lease(ticket.HandoffID, ticket.Filename, ticket.Token)
	if err != nil {
		t.Fatal(err)
	}
	// The lease alone never renews a pending ticket.
	now = now.Add(playbackHandoffPendingTTL - time.Second)
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token); err != nil {
		t.Fatalf("a lease extended the pending deadline: %v", err)
	}
	if err := lease.Activate(); err != nil {
		t.Fatalf("activate: %v", err)
	}
	lease.Release()

	// An active ticket lives on idle activity, but never past the absolute cap:
	// keep touching well inside the idle window, then cross the hard deadline.
	for step := 0; step < 23; step++ {
		now = now.Add(20 * time.Minute)
		if err := store.touch(ticket.HandoffID, ticket.Filename, ticket.Token); err != nil {
			t.Fatalf("touch at step %d: %v", step, err)
		}
	}
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token); err != nil {
		t.Fatalf("a touched active ticket was rejected: %v", err)
	}
	now = time.Unix(2000, 0).Add(playbackHandoffAbsoluteTTL + time.Second)
	if _, err := store.lookup(ticket.HandoffID, ticket.Filename, ticket.Token); !errors.Is(err, ErrHandoffTicketExpired) {
		t.Fatalf("the absolute deadline did not cap activity: %v", err)
	}

	// Revoking by attempt is terminal: the link is refused, not silently removed.
	store2 := newPlaybackHandoffStoreWithClock(func() time.Time { return now })
	ticket2, err := store2.issue(newTestHandoffIssueRequest("attempt-b"))
	if err != nil {
		t.Fatal(err)
	}
	if store2.revokeByAttempt("attempt-b") != 1 {
		t.Fatal("revokeByAttempt did not find the ticket")
	}
	if _, err := store2.lookup(ticket2.HandoffID, ticket2.Filename, ticket2.Token); !errors.Is(err, ErrHandoffTicketRetired) {
		t.Fatalf("a revoked ticket was not reported retired: %v", err)
	}
}

func TestPlaybackHandoffStoreCapacityAndPendingReplacement(t *testing.T) {
	now := time.Unix(3000, 0)
	store := newPlaybackHandoffStoreWithClock(func() time.Time { return now })
	first, err := store.issue(newTestHandoffIssueRequest("attempt-1"))
	if err != nil {
		t.Fatal(err)
	}
	reclaimed := store.revokePendingForKey("user-a", "server-a")
	if len(reclaimed) != 1 || reclaimed[0].AttemptID != "attempt-1" {
		t.Fatalf("pending replacement did not reclaim the old attempt: %#v", reclaimed)
	}
	if _, err := store.lookup(first.HandoffID, first.Filename, first.Token); !errors.Is(err, ErrHandoffTicketInvalid) {
		t.Fatalf("replaced pending ticket survived: %v", err)
	}
	for index := 0; index < playbackHandoffMaxPerUser; index++ {
		if _, err := store.issue(newTestHandoffIssueRequest(fmt.Sprintf("attempt-many-%d", index))); err != nil {
			t.Fatalf("issue %d: %v", index, err)
		}
	}
	if _, err := store.issue(newTestHandoffIssueRequest("attempt-over")); !errors.Is(err, ErrHandoffCapacity) {
		t.Fatalf("per-user capacity was not enforced: %v", err)
	}
}

func TestPlaybackHandoffTicketQueryIsFrozen(t *testing.T) {
	ticket := "eio_handoff_v1_" + strings.Repeat("ab", 24)
	cases := []struct {
		name   string
		query  string
		ok     bool
		status int
	}{
		{"single", "api_key=" + ticket, true, 0},
		{"camel", "ApiKey=" + ticket, true, 0},
		{"missing", "", false, http.StatusUnauthorized},
		{"duplicate", "api_key=" + ticket + "&api_key=" + ticket, false, http.StatusUnauthorized},
		{"two-credentials", "api_key=" + ticket + "&X-Emby-Token=" + ticket, false, http.StatusUnauthorized},
		{"extra-parameter", "api_key=" + ticket + "&t=10", false, http.StatusBadRequest},
		{"local-session", "api_key=local-session", false, http.StatusUnauthorized},
		{"strict-capability", "api_key=" + playbackCapabilityPrefix + strings.Repeat("0", playbackCapabilityTokenHex), false, http.StatusUnauthorized},
	}
	for _, testCase := range cases {
		values, err := url.ParseQuery(testCase.query)
		if err != nil {
			t.Fatalf("%s: %v", testCase.name, err)
		}
		got, failure := playbackHandoffTicketFromQuery(values)
		if testCase.ok {
			if failure != nil || got != ticket {
				t.Fatalf("%s: got token=%q failure=%#v", testCase.name, got, failure)
			}
			continue
		}
		if failure == nil || failure.Status != testCase.status {
			t.Fatalf("%s: failure=%#v, want status %d", testCase.name, failure, testCase.status)
		}
	}
}

// --- HTTP end-to-end tests --------------------------------------------------

// handoffTestState records what the fake upstream was asked and how it answered.
type handoffTestState struct {
	mu               sync.Mutex
	playbackRequests []map[string]any
	playbackQueries  []url.Values
	mediaGets        int
	mediaHeads       int
	mediaPaths       []string
	mediaQueries     []url.Values
	mediaHeaders     []http.Header
	mediaSources     []any
	mediaBody        []byte
	// mediaResponse, when set, answers the media path instead of ServeContent.
	mediaResponse func(w http.ResponseWriter, r *http.Request) bool
}

func (s *handoffTestState) addMediaRequest(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodHead {
		s.mediaHeads++
	} else {
		s.mediaGets++
	}
	s.mediaPaths = append(s.mediaPaths, r.URL.Path)
	s.mediaQueries = append(s.mediaQueries, r.URL.Query())
	s.mediaHeaders = append(s.mediaHeaders, r.Header.Clone())
}

func (s *handoffTestState) counts() (gets, heads int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mediaGets, s.mediaHeads
}

// newHandoffTestUpstream builds the isolated upstream every handoff test uses:
// one Emby-shaped login, one PlaybackInfo answer with the given MediaSources and
// one range-capable media file.
func newHandoffTestUpstream(t *testing.T, sources []any, body []byte) (*httptest.Server, *handoffTestState) {
	t.Helper()
	state := &handoffTestState{mediaSources: sources, mediaBody: body}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			state.mu.Lock()
			state.playbackRequests = append(state.playbackRequests, payload)
			state.playbackQueries = append(state.playbackQueries, r.URL.Query())
			state.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "session-a", "MediaSources": state.mediaSources})
		case strings.HasPrefix(r.URL.Path, "/Videos/item-a/"):
			state.addMediaRequest(r)
			state.mu.Lock()
			responder := state.mediaResponse
			media := state.mediaBody
			state.mu.Unlock()
			if responder != nil && responder(w, r) {
				return
			}
			http.ServeContent(w, r, "stream.mp4", time.Time{}, bytes.NewReader(media))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, state
}

func directPlaySource(id string) map[string]any {
	return map[string]any{
		"Id":                 id,
		"Name":               "Same Name",
		"Container":          "mp4",
		"SupportsDirectPlay": true,
		"DirectStreamUrl":    "/Videos/item-a/stream.mp4?api_key=tok-a",
	}
}

func issueHandoff(t *testing.T, handler http.Handler, itemID, token, sourceID string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{}
	if sourceID != "" {
		body["MediaSourceId"] = sourceID
	}
	return doAuthJSON(t, handler, http.MethodPost, "/eio/handoff/v1/Items/"+itemID, body, token)
}

func decodeHandoffIssue(t *testing.T, rr *httptest.ResponseRecorder) handoffIssueResponse {
	t.Helper()
	var issued handoffIssueResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &issued); err != nil {
		t.Fatalf("decode issue response: %v (body=%s)", err, rr.Body.String())
	}
	return issued
}

func doHandoffRequest(t *testing.T, handler http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// handoffErrorKind decodes the stable error protocol of a failed handoff request.
func handoffErrorKind(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error body: %v (body=%s)", err, rr.Body.String())
	}
	kind, _ := payload["kind"].(string)
	return kind
}

func TestPlaybackHandoffIssueStreamRangeAndHead(t *testing.T) {
	body := []byte(strings.Repeat("handoff-media-payload-", 128))
	upstream, state := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		source := app.IDStore.GetOrCreateVirtualID("source-a", serverID)
		app.IDStore.RegisterResourceParent("source", serverID, "source-a", "item-a")

		issuedResponse := issueHandoff(t, handler, item, token, source)
		if issuedResponse.Code != http.StatusCreated {
			t.Fatalf("issue status=%d body=%s", issuedResponse.Code, issuedResponse.Body.String())
		}
		if cache := issuedResponse.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") || !strings.Contains(cache, "private") {
			t.Fatalf("issue Cache-Control = %q", cache)
		}
		issued := decodeHandoffIssue(t, issuedResponse)
		if issued.MediaSourceID != source {
			t.Fatalf("MediaSourceId = %q, want the selected virtual version %q", issued.MediaSourceID, source)
		}
		if !strings.HasPrefix(issued.MediaPath, "/eio/handoff/v1/Media/") || !strings.Contains(issued.MediaPath, "api_key=") {
			t.Fatalf("MediaPath shape invalid: %q", issued.MediaPath)
		}
		if _, err := time.Parse(time.RFC3339, issued.OpenBefore); err != nil {
			t.Fatalf("OpenBefore = %q: %v", issued.OpenBefore, err)
		}
		// The negotiation was server-managed: no transcoding, no live stream and
		// the frozen upstream item/source identity.
		state.mu.Lock()
		requests := append([]map[string]any(nil), state.playbackRequests...)
		state.mu.Unlock()
		if len(requests) != 1 {
			t.Fatalf("PlaybackInfo requests = %d, want exactly one", len(requests))
		}
		if requests[0]["MediaSourceId"] != "source-a" || requests[0]["EnableTranscoding"] != false || requests[0]["AutoOpenLiveStream"] != false {
			t.Fatalf("PlaybackInfo did not use frozen direct-play parameters: %#v", requests[0])
		}

		// HEAD reaches the upstream as HEAD, answers headers only, and never
		// reserves a concurrency unit.
		gets, heads := state.counts()
		head := doHandoffRequest(t, handler, http.MethodHead, issued.MediaPath, nil)
		if head.Code != http.StatusOK || head.Body.Len() != 0 {
			t.Fatalf("HEAD status=%d bodyLen=%d", head.Code, head.Body.Len())
		}
		afterGets, afterHeads := state.counts()
		if afterGets != gets || afterHeads != heads+1 {
			t.Fatalf("HEAD upstream requests: gets %d→%d heads %d→%d", gets, afterGets, heads, afterHeads)
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
			t.Fatalf("HEAD claimed %d concurrency unit(s)", got)
		}

		// A plain GET is the first valid media read: it activates the ticket and
		// the single-source attempt.
		full := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), body) {
			t.Fatalf("GET status=%d bodyLen=%d", full.Code, full.Body.Len())
		}
		if cache := full.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") {
			t.Fatalf("media Cache-Control = %q", cache)
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 1 {
			t.Fatalf("CountForServer = %d after a confirmed handoff, want 1", got)
		}

		// Range requests keep the same physical source and answer 206 correctly.
		partial := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, map[string]string{"Range": "bytes=2-5"})
		if partial.Code != http.StatusPartialContent || !bytes.Equal(partial.Body.Bytes(), body[2:6]) {
			t.Fatalf("range status=%d body=%q", partial.Code, partial.Body.String())
		}
		if got, want := partial.Header().Get("Content-Range"), fmt.Sprintf("bytes 2-5/%d", len(body)); got != want {
			t.Fatalf("Content-Range = %q, want %q", got, want)
		}
		if got := partial.Header().Get("Accept-Ranges"); got != "bytes" {
			t.Fatalf("Accept-Ranges = %q", got)
		}
		// A range miss is forwarded without activating anything new.
		miss := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, map[string]string{"Range": "bytes=999999-"})
		if miss.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("range miss status=%d, want 416", miss.Code)
		}

		// The external player never learns the EIO login token or the handoff
		// ticket, and the upstream answer never carries the browser credential.
		state.mu.Lock()
		queries := append([]url.Values(nil), state.mediaQueries...)
		headers := append([]http.Header(nil), state.mediaHeaders...)
		state.mu.Unlock()
		ticket := issued.MediaPath[strings.Index(issued.MediaPath, "api_key=")+len("api_key="):]
		if unescaped, err := url.QueryUnescape(ticket); err == nil {
			ticket = unescaped
		}
		for _, query := range queries {
			for _, values := range query {
				for _, value := range values {
					if value == token || strings.HasPrefix(value, playbackHandoffPrefix) {
						t.Fatalf("upstream media request leaked a proxy credential: %q", value)
					}
				}
			}
		}
		for _, header := range headers {
			for name, values := range header {
				for _, value := range values {
					if value == token || strings.HasPrefix(value, playbackHandoffPrefix) {
						t.Fatalf("upstream media header %s leaked a proxy credential", name)
					}
				}
			}
		}
		for name, values := range full.Header() {
			for _, value := range values {
				if value == token || value == ticket || strings.Contains(value, "tok-a") {
					t.Fatalf("media response header %s leaked a credential", name)
				}
			}
		}
		if bytes.Contains(full.Body.Bytes(), []byte(ticket)) || bytes.Contains(full.Body.Bytes(), []byte(token)) {
			t.Fatal("media response body leaked a credential")
		}
	})
}

func TestPlaybackHandoffUnspecifiedVersionAndErrorMapping(t *testing.T) {
	body := []byte(strings.Repeat("x", 64))
	upstream, _ := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		source := app.IDStore.GetOrCreateVirtualID("source-a", serverID)

		// No version requested: the first usable instance is negotiated on the
		// caller's behalf and the actual virtual version comes back.
		issuedResponse := issueHandoff(t, handler, item, token, "")
		if issuedResponse.Code != http.StatusCreated {
			t.Fatalf("issue status=%d body=%s", issuedResponse.Code, issuedResponse.Body.String())
		}
		issued := decodeHandoffIssue(t, issuedResponse)
		if issued.MediaSourceID != source {
			t.Fatalf("MediaSourceId = %q, want the negotiated virtual version %q", issued.MediaSourceID, source)
		}

		// A version of another item is refused before any upstream request.
		otherItem := app.IDStore.GetOrCreateVirtualID("item-b", serverID)
		_ = otherItem
		foreignSource := app.IDStore.GetOrCreateVirtualID("source-b", serverID)
		app.IDStore.RegisterResourceParent("source", serverID, "source-b", "item-b")
		foreign := issueHandoff(t, handler, item, token, foreignSource)
		if foreign.Code != http.StatusBadRequest || handoffErrorKind(t, foreign) != "handoff-source-unknown" {
			t.Fatalf("foreign version: status=%d kind=%s", foreign.Code, handoffErrorKind(t, foreign))
		}
		unknown := issueHandoff(t, handler, item, token, "virtually-unknown-version")
		if unknown.Code != http.StatusBadRequest {
			t.Fatalf("unknown version status=%d", unknown.Code)
		}
		unknownItem := issueHandoff(t, handler, "virtually-unknown-item", token, "")
		if unknownItem.Code != http.StatusNotFound {
			t.Fatalf("unknown item status=%d body=%s", unknownItem.Code, unknownItem.Body.String())
		}

		// A media request without the URL ticket is unauthorized, and neither an
		// ordinary local session nor a strict playback capability is accepted.
		ticketPath := issued.MediaPath
		basePath := ticketPath[:strings.Index(ticketPath, "?")]
		if got := doHandoffRequest(t, handler, http.MethodGet, basePath, nil); got.Code != http.StatusUnauthorized {
			t.Fatalf("ticket-less media status=%d", got.Code)
		}
		if got := doHandoffRequest(t, handler, http.MethodGet, basePath+"?api_key="+url.QueryEscape(token), nil); got.Code != http.StatusUnauthorized {
			t.Fatalf("local session authorized the handoff media route: %d", got.Code)
		}
		strictCapability := playbackCapabilityPrefix + strings.Repeat("0", playbackCapabilityTokenHex)
		if got := doHandoffRequest(t, handler, http.MethodGet, basePath+"?api_key="+strictCapability, nil); got.Code != http.StatusUnauthorized {
			t.Fatalf("strict capability authorized the handoff media route: %d", got.Code)
		}
		// A swapped filename is not the frozen route identity.
		if got := doHandoffRequest(t, handler, http.MethodGet, strings.Replace(ticketPath, "video.mp4", "video.mkv", 1), nil); got.Code != http.StatusUnauthorized {
			t.Fatalf("filename swap status=%d", got.Code)
		}
		// Extra client parameters are refused instead of being forwarded.
		if got := doHandoffRequest(t, handler, http.MethodGet, ticketPath+"&t=30", nil); got.Code != http.StatusBadRequest {
			t.Fatalf("extra parameter status=%d", got.Code)
		}
		// A tampered ticket is refused.
		tampered := ticketPath[:len(ticketPath)-2] + "aa"
		if strings.HasSuffix(ticketPath, "aa") {
			tampered = ticketPath[:len(ticketPath)-2] + "bb"
		}
		if got := doHandoffRequest(t, handler, http.MethodGet, tampered, nil); got.Code != http.StatusUnauthorized {
			t.Fatalf("tampered ticket status=%d", got.Code)
		}
	})
}

func TestPlaybackHandoffExpiresAndRevocation(t *testing.T) {
	body := []byte(strings.Repeat("y", 32))
	upstream, _ := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		// Advance only the ticket store's clock: the pending window elapses, so a
		// matched link is an explicit 410 rather than an unknown 401.
		app.PlaybackHandoffs.now = func() time.Time { return time.Now().Add(playbackHandoffPendingTTL + time.Minute) }
		expired := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if expired.Code != http.StatusGone || handoffErrorKind(t, expired) != "handoff-ticket-expired" {
			t.Fatalf("expired ticket status=%d kind=%s", expired.Code, handoffErrorKind(t, expired))
		}
		app.PlaybackHandoffs.now = time.Now

		// A revoked local session invalidates the next media request immediately.
		fresh := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		if !app.Auth.RevokeToken(token) {
			t.Fatal("failed to revoke the local session")
		}
		revoked := doHandoffRequest(t, handler, http.MethodGet, fresh.MediaPath, nil)
		if revoked.Code != http.StatusUnauthorized {
			t.Fatalf("revoked session status=%d body=%s", revoked.Code, revoked.Body.String())
		}
	})
}

func TestPlaybackHandoffNarrowedGrantForbidden(t *testing.T) {
	body := []byte(strings.Repeat("z", 32))
	upstream, _ := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))

		info := app.Auth.ValidateToken(token)
		if info == nil {
			t.Fatal("regular user token did not validate")
		}
		// Narrowing to a server this handoff does not use is the live-grant change
		// the next range request must observe. (An empty list is this project's
		// "unrestricted" marker, so an unrelated ID is the narrowing state.)
		onlyOther := []string{"unrelated-server"}
		if err := app.UserStore.Update(info.UserID, nil, nil, nil, &onlyOther); err != nil {
			t.Fatalf("narrow grants: %v", err)
		}
		forbidden := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if forbidden.Code != http.StatusForbidden || handoffErrorKind(t, forbidden) != "handoff-source-forbidden" {
			t.Fatalf("narrowed grant status=%d kind=%s", forbidden.Code, handoffErrorKind(t, forbidden))
		}
	})
}

func TestPlaybackHandoffSecondLinkAndUnsupportedSource(t *testing.T) {
	body := []byte(strings.Repeat("w", 32))
	upstream, _ := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		first := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		if got := doHandoffRequest(t, handler, http.MethodGet, first.MediaPath, nil); got.Code != http.StatusOK {
			t.Fatalf("first link status=%d", got.Code)
		}
		// The first link is active: a second link for the same user and server is
		// refused by the shared capacity until the reconnect grace elapses.
		second := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		busy := doHandoffRequest(t, handler, http.MethodGet, second.MediaPath, nil)
		if busy.Code != http.StatusTooManyRequests || handoffErrorKind(t, busy) != "handoff-capacity" {
			t.Fatalf("second link status=%d kind=%s", busy.Code, handoffErrorKind(t, busy))
		}
	})
}

func TestPlaybackHandoffRejectsUnsupportedSources(t *testing.T) {
	cases := map[string]map[string]any{
		"transcode-only": {"Id": "source-a", "Name": "v", "Container": "mp4"},
		"hls":            {"Id": "source-a", "Name": "v", "Container": "m3u8", "SupportsDirectPlay": true, "DirectStreamUrl": "/Videos/item-a/master.m3u8?api_key=tok-a"},
		"live":           {"Id": "source-a", "Name": "v", "Container": "mp4", "IsLiveStream": true},
		"unknown":        {"Id": "source-a", "Name": "v"},
	}
	for name, source := range cases {
		t.Run(name, func(t *testing.T) {
			upstream, _ := newHandoffTestUpstream(t, []any{source}, []byte("data"))
			withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				serverID := app.Upstream.Clients()[0].ID
				item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
				rr := issueHandoff(t, handler, item, token, "")
				if rr.Code != http.StatusUnsupportedMediaType || handoffErrorKind(t, rr) != "handoff-source-unsupported" {
					t.Fatalf("status=%d kind=%s body=%s", rr.Code, handoffErrorKind(t, rr), rr.Body.String())
				}
			})
		})
	}
}

func TestPlaybackHandoffMediaRejectsNonMediaAndUpstreamFailure(t *testing.T) {
	cases := map[string]struct {
		respond  func(w http.ResponseWriter, r *http.Request) bool
		wantKind string
		wantCode int
	}{
		"json": {
			respond: func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"error":"nope"}`))
				return true
			},
			wantKind: "handoff-stream-not-media",
			wantCode: http.StatusBadGateway,
		},
		"html": {
			respond: func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte("<html></html>"))
				return true
			},
			wantKind: "handoff-stream-not-media",
			wantCode: http.StatusBadGateway,
		},
		"empty": {
			respond: func(w http.ResponseWriter, r *http.Request) bool {
				w.WriteHeader(http.StatusOK)
				return true
			},
			wantKind: "handoff-stream-failed",
			wantCode: http.StatusBadGateway,
		},
		"upstream": {
			respond: func(w http.ResponseWriter, r *http.Request) bool {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			},
			wantKind: "handoff-stream-failed",
			wantCode: http.StatusBadGateway,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			upstream, state := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, []byte("data"))
			state.mu.Lock()
			state.mediaResponse = testCase.respond
			state.mu.Unlock()
			withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				serverID := app.Upstream.Clients()[0].ID
				item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
				issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
				rr := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
				if rr.Code != testCase.wantCode || handoffErrorKind(t, rr) != testCase.wantKind {
					t.Fatalf("status=%d kind=%s body=%s", rr.Code, handoffErrorKind(t, rr), rr.Body.String())
				}
				if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
					t.Fatalf("a failed media response kept %d capacity unit(s)", got)
				}
			})
		})
	}
}

func mustCreated(t *testing.T, rr *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if rr.Code != http.StatusCreated {
		t.Fatalf("issue status=%d body=%s", rr.Code, rr.Body.String())
	}
	return rr
}

// A user-visible version choice must win even when two upstream instances expose
// the same display name: the frozen MediaSourceId, not the name, decides the
// physical source and therefore the bytes the external player receives.
func TestPlaybackHandoffSelectsRequestedVersionAmongSameNamedSources(t *testing.T) {
	body := []byte("version-specific-bytes")
	sourceA := map[string]any{
		"Id": "source-a", "Name": "Same Name", "Container": "mp4", "SupportsDirectPlay": true,
		"DirectStreamUrl": "/Videos/item-a/stream-a.mp4?api_key=tok-a",
	}
	sourceB := map[string]any{
		"Id": "source-b", "Name": "Same Name", "Container": "mp4", "SupportsDirectPlay": true,
		"DirectStreamUrl": "/Videos/item-a/stream-b.mp4?api_key=tok-a",
	}
	upstream, state := newHandoffTestUpstream(t, []any{sourceA, sourceB}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		sourceBVirtual := app.IDStore.GetOrCreateVirtualID("source-b", serverID)
		app.IDStore.RegisterResourceParent("source", serverID, "source-b", "item-a")

		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, sourceBVirtual)))
		if issued.MediaSourceID != sourceBVirtual {
			t.Fatalf("MediaSourceId = %q, want the requested same-named version %q", issued.MediaSourceID, sourceBVirtual)
		}
		full := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), body) {
			t.Fatalf("selected-version GET status=%d bodyLen=%d", full.Code, full.Body.Len())
		}
		state.mu.Lock()
		paths := append([]string(nil), state.mediaPaths...)
		state.mu.Unlock()
		if len(paths) == 0 || !strings.Contains(paths[len(paths)-1], "stream-b.mp4") {
			t.Fatalf("media was fetched from %#v, want the selected version's stream-b.mp4", paths)
		}
	})
}

// A cross-origin redirect is followed without forwarding this proxy's login token,
// the handoff ticket or the upstream credential to the external target.
func TestPlaybackHandoffCrossOriginRedirectDropsCredentials(t *testing.T) {
	body := []byte("cdn-media-bytes")
	var mu sync.Mutex
	var externalHeaders []http.Header
	var externalQueries []url.Values
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		externalHeaders = append(externalHeaders, r.Header.Clone())
		externalQueries = append(externalQueries, r.URL.Query())
		mu.Unlock()
		http.ServeContent(w, r, "file.mp4", time.Time{}, bytes.NewReader(body))
	}))
	defer external.Close()

	upstream, state := newHandoffTestUpstream(t, []any{directPlaySource("source-a")}, body)
	state.mu.Lock()
	state.mediaResponse = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, external.URL+"/cdn/file.mp4", http.StatusFound)
		return true
	}
	state.mu.Unlock()
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		full := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), body) {
			t.Fatalf("redirected GET status=%d bodyLen=%d", full.Code, full.Body.Len())
		}
		mu.Lock()
		headers := append([]http.Header(nil), externalHeaders...)
		queries := append([]url.Values(nil), externalQueries...)
		mu.Unlock()
		if len(headers) == 0 {
			t.Fatal("the external redirect target was never requested")
		}
		for _, header := range headers {
			if header.Get("X-Emby-Token") != "" || header.Get("Authorization") != "" {
				t.Fatal("the external target received upstream or EIO authorization")
			}
			if header.Get("X-Emby-Device-Id") != "" || header.Get("X-Emby-Client") != "" {
				t.Fatal("the external target received the managed device identity")
			}
		}
		for _, query := range queries {
			for _, values := range query {
				for _, value := range values {
					if value == token || value == "tok-a" || strings.HasPrefix(value, playbackHandoffPrefix) {
						t.Fatal("the external target received a proxy or upstream credential")
					}
				}
			}
		}
	})
}

// A version that lives on a second upstream is routed to that instance only:
// the same display name on both servers must not decide the route.
func TestPlaybackHandoffRoutesToSelectedSecondUpstream(t *testing.T) {
	bodyA, bodyB := []byte("server-a-bytes"), []byte("server-b-bytes")
	sourceA := map[string]any{
		"Id": "source-a", "Name": "Same Name", "Container": "mp4", "SupportsDirectPlay": true,
		"DirectStreamUrl": "/Videos/item-a/stream-a.mp4?api_key=tok-a",
	}
	sourceB := map[string]any{
		"Id": "source-b", "Name": "Same Name", "Container": "mp4", "SupportsDirectPlay": true,
		"DirectStreamUrl": "/Videos/item-a/stream-b.mp4?api_key=tok-b",
	}
	a, aState := newHandoffTestUpstream(t, []any{sourceA}, bodyA)
	b, bState := newHandoffTestUpstream(t, []any{sourceB}, bodyB)
	withTempAppConfig(t, dualUpstreamConfig(a.URL, b.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverA := app.Upstream.Clients()[0].ID
		serverB := app.Upstream.Clients()[1].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(item, "item-a", serverB)
		sourceBVirtual := app.IDStore.GetOrCreateVirtualID("source-b", serverB)
		app.IDStore.RegisterResourceParent("source", serverB, "source-b", "item-a")

		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, sourceBVirtual)))
		if issued.MediaSourceID != sourceBVirtual {
			t.Fatalf("MediaSourceId = %q, want %q", issued.MediaSourceID, sourceBVirtual)
		}
		full := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), bodyB) {
			t.Fatalf("second-instance GET status=%d body=%q", full.Code, full.Body.String())
		}
		if gets, heads := aState.counts(); gets != 0 || heads != 0 {
			t.Fatalf("the unselected upstream was queried: gets=%d heads=%d", gets, heads)
		}
		if gets, _ := bState.counts(); gets != 1 {
			t.Fatalf("the selected upstream media GETs = %d, want 1", gets)
		}
	})
}

// A real Emby that only advertises SupportsDirectPlay (no DirectStreamUrl) gets
// the canonical static file URL, validated by the same direct-stream layer.
func TestPlaybackHandoffSupportsDirectPlayStaticFallback(t *testing.T) {
	body := []byte(strings.Repeat("static-", 40))
	source := map[string]any{"Id": "source-a", "Name": "v", "Container": "mp4", "SupportsDirectPlay": true}
	upstream, state := newHandoffTestUpstream(t, []any{source}, body)
	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("item-a", serverID)
		issued := decodeHandoffIssue(t, mustCreated(t, issueHandoff(t, handler, item, token, "")))
		full := doHandoffRequest(t, handler, http.MethodGet, issued.MediaPath, nil)
		if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), body) {
			t.Fatalf("static fallback GET status=%d bodyLen=%d", full.Code, full.Body.Len())
		}
		state.mu.Lock()
		paths := append([]string(nil), state.mediaPaths...)
		queries := append([]url.Values(nil), state.mediaQueries...)
		state.mu.Unlock()
		if len(paths) == 0 || !strings.HasSuffix(paths[len(paths)-1], "/Videos/item-a/stream.mp4") {
			t.Fatalf("static fallback requested %#v", paths)
		}
		query := queries[len(queries)-1]
		if queryValue(query, "Static") != "true" || queryValue(query, "MediaSourceId") != "source-a" {
			t.Fatalf("static fallback query = %v", query)
		}
	})
}
