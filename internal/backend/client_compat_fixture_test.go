package backend

// Shared fixture for the client compatibility work packages (execution package
// A): two synthetic loopback upstreams, several local accounts, a hidden
// library, and a request log that records method, path, query and headers so a
// test can prove a handler answered locally (zero upstream calls) or that a
// credential was stripped before it left the process. No fixture talks to a real
// upstream or to the running application.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// compatClientRequest is one request recorded by the synthetic upstream.
type compatClientRequest struct {
	method  string
	path    string
	query   url.Values
	headers http.Header
}

// compatClientUpstream is a small Emby-compatible server: it answers login,
// public system info, user views, item detail and the item auxiliary entries.
// Every request is recorded before it is answered.
type compatClientUpstream struct {
	name   string
	userID string
	// server is the running listener; a test may Close it to make the upstream
	// unreachable (the fixture cleanup closes it again, which is a no-op).
	server *httptest.Server

	mu        sync.Mutex
	requests  []compatClientRequest
	items     map[string]map[string]any
	aux       map[string][]map[string]any
	auxStatus map[string]int
	auxDelay  map[string]time.Duration
}

func newCompatClientUpstream(name, userID string) *compatClientUpstream {
	return &compatClientUpstream{
		name:      name,
		userID:    userID,
		items:     map[string]map[string]any{},
		aux:       map[string][]map[string]any{},
		auxStatus: map[string]int{},
		auxDelay:  map[string]time.Duration{},
	}
}

// auxKey names one (entry, item) pair of the fixture.
func compatClientAuxKey(kind, originalID string) string { return kind + "/" + originalID }

func (u *compatClientUpstream) addItem(originalID string, item map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if item == nil {
		item = map[string]any{}
	}
	item["Id"] = originalID
	u.items[originalID] = item
}

func (u *compatClientUpstream) setAux(kind, originalID string, items []map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.aux[compatClientAuxKey(kind, originalID)] = append([]map[string]any(nil), items...)
}

func (u *compatClientUpstream) setAuxStatus(kind, originalID string, status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.auxStatus[compatClientAuxKey(kind, originalID)] = status
}

func (u *compatClientUpstream) setAuxDelay(kind, originalID string, delay time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.auxDelay[compatClientAuxKey(kind, originalID)] = delay
}

func (u *compatClientUpstream) snapshot() []compatClientRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]compatClientRequest(nil), u.requests...)
}

func (u *compatClientUpstream) hitCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

// auxResponse returns the configured auxiliary body and status for one entry.
func (u *compatClientUpstream) auxResponse(kind, originalID string) ([]map[string]any, int, time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	key := compatClientAuxKey(kind, originalID)
	return append([]map[string]any(nil), u.aux[key]...), u.auxStatus[key], u.auxDelay[key]
}

func (u *compatClientUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.requests = append(u.requests, compatClientRequest{
			method:  r.Method,
			path:    r.URL.Path,
			query:   cloneValues(r.URL.Query()),
			headers: r.Header.Clone(),
		})
		u.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-" + u.userID,
				"User":        map[string]any{"Id": u.userID, "Name": u.userID},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-" + u.userID, "ServerName": u.name})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/"+u.userID+"/Views":
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		case r.Method == http.MethodGet:
			u.serveRead(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	u.mu.Lock()
	u.server = srv
	u.mu.Unlock()
	t.Cleanup(srv.Close)
	return srv
}

// serveRead answers item detail and the four auxiliary entries.
func (u *compatClientUpstream) serveRead(w http.ResponseWriter, r *http.Request) {
	itemPrefix := "/Users/" + u.userID + "/Items/"
	switch {
	case strings.HasPrefix(r.URL.Path, itemPrefix):
		rest := strings.TrimPrefix(r.URL.Path, itemPrefix)
		parts := strings.Split(rest, "/")
		originalID := parts[0]
		kind := ""
		if len(parts) > 1 {
			kind = parts[1]
		}
		if len(parts) == 1 {
			u.mu.Lock()
			item := u.items[originalID]
			u.mu.Unlock()
			if item == nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, item)
			return
		}
		u.serveAuxiliary(w, kind, originalID)
	case strings.HasPrefix(r.URL.Path, "/Videos/") && strings.HasSuffix(r.URL.Path, "/AdditionalParts"):
		originalID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Videos/"), "/AdditionalParts")
		u.serveAuxiliary(w, "AdditionalParts", originalID)
	default:
		http.NotFound(w, r)
	}
}

func (u *compatClientUpstream) serveAuxiliary(w http.ResponseWriter, kind, originalID string) {
	items, status, delay := u.auxResponse(kind, originalID)
	if delay > 0 {
		time.Sleep(delay)
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if kind == "Intros" {
		writeJSON(w, http.StatusOK, map[string]any{
			"Items":            toAnySlice(items),
			"TotalRecordCount": len(items),
			"StartIndex":       0,
		})
		return
	}
	writeJSON(w, http.StatusOK, toAnySlice(items))
}

// compatClientFixture is one running test app with two online synthetic
// upstreams and three local accounts (administrator, user-one, user-two).
type compatClientFixture struct {
	app     *App
	handler http.Handler
	// serverA/serverB are the stable local upstream IDs the ID store maps to,
	// not the synthetic server IDs the fake upstreams announce.
	serverA   string
	serverB   string
	upstreamA *compatClientUpstream
	upstreamB *compatClientUpstream

	adminToken string
	user       *User
	userToken  string
	other      *User
	otherToken string
}

// upstreamHits counts every request the two synthetic upstreams received since
// the app started (login included). A test that must prove a handler answered
// locally records this before the request and compares afterwards.
func (f *compatClientFixture) upstreamHits() int {
	return f.upstreamA.hitCount() + f.upstreamB.hitCount()
}

// withClientCompatFixture builds the shared environment. globalTimeoutMS is the
// app's per-operation budget; auxiliary timeout tests pass a small value.
func withClientCompatFixture(t *testing.T, globalTimeoutMS int, fn func(f *compatClientFixture)) {
	t.Helper()
	upstreamA := newCompatClientUpstream("Test A", "upstream-a")
	upstreamB := newCompatClientUpstream("Test B", "upstream-b")
	serverA := upstreamA.start(t)
	serverB := upstreamB.start(t)
	config := compatAppConfig("client-compat", globalTimeoutMS, serverA.URL, serverB.URL)
	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		f := &compatClientFixture{
			app:       app,
			handler:   handler,
			upstreamA: upstreamA,
			upstreamB: upstreamB,
		}
		clients := app.Upstream.Clients()
		if len(clients) != 2 {
			t.Fatalf("upstream clients = %d, want 2", len(clients))
		}
		f.serverA = clients[0].ID
		f.serverB = clients[1].ID
		f.adminToken = loginToken(t, handler, "secret")
		f.user, f.userToken = compatCreateUser(t, app, handler, f.adminToken, "user-one", nil)
		f.other, f.otherToken = compatCreateUser(t, app, handler, f.adminToken, "user-two", nil)
		fn(f)
	})
}

// compatCreateRestrictedUser creates a local account with a parental ceiling and
// returns it together with its login token. The fixture's other accounts are
// unrestricted, so a restriction test gets its own account.
func compatCreateRestrictedUser(t *testing.T, app *App, handler http.Handler, adminToken, username string, maxRating int) (*User, string) {
	t.Helper()
	body := map[string]any{
		"username":          username,
		"password":          username + "12345",
		"maxParentalRating": maxRating,
	}
	rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", body, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create restricted user %s: status=%d body=%s", username, rr.Code, rr.Body.String())
	}
	var user *User
	for _, candidate := range app.UserStore.List() {
		if candidate.Username == username {
			user = candidate
			break
		}
	}
	if user == nil {
		t.Fatalf("created restricted user %s not found in the user store", username)
	}
	token := loginTokenAs(t, handler, username, username+"12345")
	return user, token
}

// doClientCompatRequest sends one authenticated request and returns the
// recorder. A legacy credential may be attached by the caller on the request, so
// this helper only sets the ordinary X-Emby-Token.
func doClientCompatRequest(t *testing.T, handler http.Handler, method, target, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, handler, method, target, body, token)
}

// doClientCompatHeaderRequest sends a request with the token in an arbitrary
// header instead of X-Emby-Token.
func doClientCompatHeaderRequest(t *testing.T, handler http.Handler, method, target, header, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if header != "" {
		req.Header.Set(header, token)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}
