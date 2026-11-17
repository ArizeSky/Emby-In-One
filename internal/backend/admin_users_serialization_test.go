package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A user mutation reads the record, validates it and then writes three places:
// the user store, the hidden-library table and the token registry. Two concurrent
// admin saves could interleave those writes (a disabled user keeping a live token,
// or hidden libraries applied to a user whose policy never landed), so the three
// routes run under the same adminMutationMu the upstream and settings handlers use.
//
// The assertion is deliberately lock-based rather than a concurrent-write race:
// holding the mutex must block the request, which is exactly the serialization the
// fix adds.
func TestAdminUserMutationsSerializeOnAdminMutationMu(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "gina", "password": "gina1234"}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user: status=%d body=%s", rr.Code, rr.Body.String())
		}
		var created map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode create response: %v", err)
		}
		userID, _ := created["id"].(string)
		if userID == "" {
			t.Fatalf("no user id in create response: %s", rr.Body.String())
		}

		app.adminMutationMu.Lock()
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			close(started)
			doAuthJSON(t, handler, http.MethodPut, "/admin/api/users/"+userID,
				map[string]any{"enabled": false}, adminToken)
		}()
		<-started
		select {
		case <-done:
			t.Fatal("user update completed while adminMutationMu was held: the handler is not serialized")
		case <-time.After(250 * time.Millisecond):
		}
		app.adminMutationMu.Unlock()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("user update did not complete after adminMutationMu was released")
		}
	})
}
