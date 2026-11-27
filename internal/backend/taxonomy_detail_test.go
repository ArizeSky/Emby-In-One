package backend

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// taxonomyTestUpstream is a synthetic Emby upstream for the items-by-name
// routes. It serves login, public system info, the user's views, item lists
// (with a synthetic person filter), taxonomy entities by name, item metadata by
// ID and item images. Person lookups are counted so a test can prove that a
// server outside the request's grant scope is never asked.
type taxonomyTestUpstream struct {
	serverName     string
	upstreamUserID string

	mu             sync.Mutex
	persons        map[string]map[string]any
	personCaseFold bool
	personFail     bool
	personLookups  int
	personUserIDs  []string
	itemsByID      map[string]map[string]any
	images         map[string]string
	views          []map[string]any
	libraryItems   map[string][]map[string]any
	rootItems      []map[string]any
	recordedItems  []compatItemsRequest
}

func newTaxonomyTestUpstream(serverName, upstreamUserID string) *taxonomyTestUpstream {
	return &taxonomyTestUpstream{
		serverName:     serverName,
		upstreamUserID: upstreamUserID,
		persons:        map[string]map[string]any{},
		itemsByID:      map[string]map[string]any{},
		images:         map[string]string{},
		libraryItems:   map[string][]map[string]any{},
	}
}

func (u *taxonomyTestUpstream) addPerson(dto map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	name, _ := dto["Name"].(string)
	u.persons[name] = dto
	if id, _ := dto["Id"].(string); id != "" {
		u.itemsByID[id] = dto
	}
}

func (u *taxonomyTestUpstream) addImage(itemID, body string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.images[itemID] = body
}

func (u *taxonomyTestUpstream) setPersonFailure(fail bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.personFail = fail
}

func (u *taxonomyTestUpstream) setPersonCaseFold(enabled bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.personCaseFold = enabled
}

func (u *taxonomyTestUpstream) personRequestCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.personLookups
}

func (u *taxonomyTestUpstream) personRequestUserIDs() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.personUserIDs...)
}

func (u *taxonomyTestUpstream) itemRequests() []compatItemsRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]compatItemsRequest(nil), u.recordedItems...)
}

func (u *taxonomyTestUpstream) handleItems(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	u.mu.Lock()
	u.recordedItems = append(u.recordedItems, compatItemsRequest{query: cloneValues(query)})
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	recursive := strings.EqualFold(firstQueryValue(query, "Recursive", "recursive"), "true")
	var items []map[string]any
	switch {
	case parentID != "":
		items = append([]map[string]any(nil), u.libraryItems[parentID]...)
	case recursive:
		items = append([]map[string]any(nil), u.rootItems...)
	default:
		items = append([]map[string]any(nil), u.views...)
	}
	u.mu.Unlock()
	if people := splitQueryList(firstQueryValue(query, "PersonIds", "personIds", "personids")); len(people) > 0 {
		kept := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if taxonomyItemHasPerson(item, people) {
				kept = append(kept, item)
			}
		}
		items = kept
	}
	rows := make([]map[string]any, 0, len(items))
	for _, item := range items {
		clone := make(map[string]any, len(item))
		for key, value := range item {
			if key == "_personIds" {
				continue
			}
			clone[key] = value
		}
		rows = append(rows, clone)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            toAnySlice(rows),
		"TotalRecordCount": len(rows),
		"StartIndex":       0,
	})
}

func taxonomyItemHasPerson(item map[string]any, personIDs []string) bool {
	owned, _ := item["_personIds"].([]any)
	for _, raw := range owned {
		id, _ := raw.(string)
		if containsString(personIDs, id) {
			return true
		}
	}
	return false
}

func (u *taxonomyTestUpstream) handlePersonByName(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/Persons/")
	u.mu.Lock()
	u.personLookups++
	u.personUserIDs = append(u.personUserIDs, firstQueryValue(r.URL.Query(), "UserId"))
	fail := u.personFail
	dto := u.persons[name]
	if dto == nil && u.personCaseFold {
		for candidate, candidateDTO := range u.persons {
			if strings.EqualFold(candidate, name) {
				dto = candidateDTO
				break
			}
		}
	}
	u.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if dto == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func (u *taxonomyTestUpstream) handleItemByID(w http.ResponseWriter, r *http.Request, itemID string) {
	u.mu.Lock()
	item := u.itemsByID[itemID]
	u.mu.Unlock()
	if item == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (u *taxonomyTestUpstream) handleImage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/Items/")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		http.NotFound(w, r)
		return
	}
	itemID := rest[:slash]
	u.mu.Lock()
	body, ok := u.images[itemID]
	u.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("ETag", `"`+itemID+`"`)
	_, _ = w.Write([]byte(body))
}

func (u *taxonomyTestUpstream) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/Users/AuthenticateByName"):
			writeJSON(w, http.StatusOK, map[string]any{
				"AccessToken": "tok-" + u.upstreamUserID,
				"User":        map[string]any{"Id": u.upstreamUserID, "Name": u.upstreamUserID},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/System/Info/Public"):
			writeJSON(w, http.StatusOK, map[string]any{"Id": "srv-" + u.upstreamUserID, "ServerName": u.serverName})
		case r.Method == http.MethodGet && path == "/Users/"+u.upstreamUserID+"/Views":
			u.mu.Lock()
			views := append([]map[string]any(nil), u.views...)
			u.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(views), "TotalRecordCount": len(views)})
		case r.Method == http.MethodGet && path == "/Users/"+u.upstreamUserID+"/Items":
			u.handleItems(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/Users/"+u.upstreamUserID+"/Items/"):
			u.handleItemByID(w, r, strings.TrimPrefix(path, "/Users/"+u.upstreamUserID+"/Items/"))
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/Items/") && strings.Contains(path, "/Images/"):
			u.handleImage(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/Persons/"):
			u.handlePersonByName(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// taxonomyPersonDTO is the minimal items-by-name Person DTO the routes consume.
func taxonomyPersonDTO(id, name string, primaryTag string, providers map[string]any) map[string]any {
	dto := map[string]any{"Id": id, "Name": name, "Type": "Person"}
	if primaryTag != "" {
		dto["ImageTags"] = map[string]any{"Primary": primaryTag}
	}
	if len(providers) > 0 {
		dto["ProviderIds"] = providers
	}
	return dto
}

// taxonomyWorkItem is one credited item. The synthetic _personIds field is the
// fixture's person relation: the upstream translates the client's virtual person
// ID before it reaches this map, so the filter sees a physical person ID here.
func taxonomyWorkItem(id, name, personID, rating string, year int) map[string]any {
	return map[string]any{
		"Id":             id,
		"Name":           name,
		"Type":           "Movie",
		"OfficialRating": rating,
		"ProductionYear": float64(year),
		"_personIds":     []any{personID},
	}
}

func taxonomyTestEscape(name string) string {
	return "/Persons/" + url.PathEscape(name)
}

// TestTaxonomyDetailDisambiguatesPeople covers the person lookup contract: one
// proven entity across servers merges, same-name strangers stay ambiguous, only
// exact names (plus the case variant the upstream observably answered) resolve,
// a known virtual ID survives one copy going offline, revoked grants drop the
// invisible candidate before it can be queried, and an unresolvable image is a
// 404 while a resolved one is served.
func TestTaxonomyDetailDisambiguatesPeople(t *testing.T) {
	t.Run("same provider id merges across servers", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Alice", "tag-a", map[string]any{"Tmdb": "42"}))
		a.addImage("person-a", "IMG-A")
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Alice", "tag-b", map[string]any{"Tmdb": "42"}))
		b.addImage("person-b", "IMG-B")
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice"), nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("person detail: status=%d body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			id, _ := payload["Id"].(string)
			if id == "" || id == "person-a" || id == "person-b" {
				t.Fatalf("person detail must carry a virtual ID, got %q (%s)", id, rr.Body.String())
			}
			if payload["Type"] != "Person" {
				t.Fatalf("person detail Type = %v, want Person", payload["Type"])
			}
			if payload["Name"] != "Alice" {
				t.Fatalf("person detail Name = %v, want Alice", payload["Name"])
			}
			tags, _ := payload["ImageTags"].(map[string]any)
			if tag, _ := tags["Primary"].(string); tag == "" {
				t.Fatalf("person detail carried no Primary image tag: %s", rr.Body.String())
			}
			instances := app.IDStore.PhysicalInstances(id)
			if len(instances) != 2 {
				t.Fatalf("proven aliases = %d, want 2 (%#v)", len(instances), instances)
			}
			// A proven alias family re-resolves through the same virtual ID.
			again := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice"), nil, token)
			if again.Code != http.StatusOK {
				t.Fatalf("second person detail: status=%d body=%s", again.Code, again.Body.String())
			}
			if got := compatDecode(t, again.Body.Bytes())["Id"]; got != id {
				t.Fatalf("virtual ID is not stable: %v then %v", id, got)
			}
			// The upstream account identity (not the client's UserId) addressed
			// each server.
			seenUserIDs := map[string]bool{}
			for _, uid := range a.personRequestUserIDs() {
				seenUserIDs[uid] = true
			}
			for _, uid := range b.personRequestUserIDs() {
				seenUserIDs[uid] = true
			}
			if !seenUserIDs["user-a"] || !seenUserIDs["user-b"] {
				t.Fatalf("person lookups used %v, want each upstream account", seenUserIDs)
			}
		})
	})

	t.Run("same name without identity evidence is ambiguous", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Twin", "", map[string]any{"Tmdb": "1"}))
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Twin", "", map[string]any{"Tmdb": "2"}))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Twin"), nil, token)
			if rr.Code != http.StatusConflict {
				t.Fatalf("ambiguous person: status=%d body=%s", rr.Code, rr.Body.String())
			}
			if payload := compatDecode(t, rr.Body.Bytes()); payload["kind"] != "taxonomy-detail-ambiguous" {
				t.Fatalf("ambiguous person kind = %v (%s)", payload["kind"], rr.Body.String())
			}
		})
	})

	t.Run("exact name and observable case semantics", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-cn", "张 三", "", nil))
		a.addPerson(taxonomyPersonDTO("person-ce", "Céline", "", nil))
		a.setPersonCaseFold(true)
		b := newTaxonomyTestUpstream("b", "user-b")
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("张 三"), nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("chinese/space name: status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := compatDecode(t, rr.Body.Bytes())["Name"]; got != "张 三" {
				t.Fatalf("chinese/space name returned %v", got)
			}
			// A different string is not the same name.
			if rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("张三"), nil, token); rr.Code != http.StatusNotFound {
				t.Fatalf("different name status = %d, want 404; body=%s", rr.Code, rr.Body.String())
			}
			// The upstream observably resolves a case-only variation, so the
			// route answers it with the canonical upstream spelling.
			caseRR := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("céline"), nil, token)
			if caseRR.Code != http.StatusOK {
				t.Fatalf("case variant: status=%d body=%s", caseRR.Code, caseRR.Body.String())
			}
			if got := compatDecode(t, caseRR.Body.Bytes())["Name"]; got != "Céline" {
				t.Fatalf("case variant returned %v, want the upstream spelling", got)
			}
			// Over-long names are a client error, not an upstream query.
			before := a.personRequestCount()
			long := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape(strings.Repeat("x", 240)), nil, token)
			if long.Code != http.StatusBadRequest {
				t.Fatalf("over-long name status = %d, want 400; body=%s", long.Code, long.Body.String())
			}
			if after := a.personRequestCount(); after != before {
				t.Fatalf("over-long name reached the upstream: %d -> %d", before, after)
			}
		})
	})

	t.Run("known virtual id serves a proven alias when the primary copy is offline", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Alice", "tag-a", map[string]any{"Tmdb": "42"}))
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Alice", "tag-b", map[string]any{"Tmdb": "42"}))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice"), nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("initial person detail: status=%d body=%s", rr.Code, rr.Body.String())
			}
			virtualID, _ := compatDecode(t, rr.Body.Bytes())["Id"].(string)
			primaryID := app.Upstream.Clients()[0].ID
			app.Upstream.ClientByID(primaryID).setOffline("test primary offline")
			byID := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape(virtualID), nil, token)
			if byID.Code != http.StatusOK {
				t.Fatalf("virtual id with primary offline: status=%d body=%s", byID.Code, byID.Body.String())
			}
			payload := compatDecode(t, byID.Body.Bytes())
			if payload["Id"] != virtualID {
				t.Fatalf("virtual id changed: %v -> %v", virtualID, payload["Id"])
			}
			if payload["Name"] != "Alice" {
				t.Fatalf("alias copy metadata Name = %v, want Alice", payload["Name"])
			}
		})
	})

	t.Run("known virtual id resolves physical metadata without a name hint", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-manual", "Manual Person", "", nil))
		serverA := a.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			virtualID := app.IDStore.GetOrCreateVirtualID("person-manual", app.Upstream.Clients()[0].ID)
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape(virtualID), nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("physical-id person detail: status=%d body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			if payload["Id"] != virtualID || payload["Name"] != "Manual Person" {
				t.Fatalf("physical-id person detail = %#v", payload)
			}
		})
	})

	t.Run("a revoked grant drops the invisible candidate", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Bob", "", map[string]any{"Tmdb": "7"}))
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Bob", "", map[string]any{"Tmdb": "8"}))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			adminToken := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			user, token := compatCreateUser(t, app, handler, adminToken, "bob", []string{serverAID})
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Bob"), nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("granted person detail: status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := b.personRequestCount(); got != 0 {
				t.Fatalf("a server outside the grant was queried %d times", got)
			}
			// Widening the live grant makes the second same-name entity visible,
			// so the same name is now ambiguous instead of silently picked.
			allServers := []string{serverAID, app.Upstream.Clients()[1].ID}
			if err := app.UserStore.Update(user.ID, nil, nil, nil, &allServers); err != nil {
				t.Fatalf("update grants: %v", err)
			}
			widened := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Bob"), nil, token)
			if widened.Code != http.StatusConflict {
				t.Fatalf("widened grant person detail: status=%d body=%s", widened.Code, widened.Body.String())
			}
			if a.personRequestCount() == 0 || b.personRequestCount() == 0 {
				t.Fatalf("both granted servers should be queried: a=%d b=%d", a.personRequestCount(), b.personRequestCount())
			}
		})
	})

	t.Run("images follow the resolved entity", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Alice", "tag-a", map[string]any{"Tmdb": "42"}))
		a.addImage("person-a", "IMG-A")
		a.addPerson(taxonomyPersonDTO("person-nopic", "NoPic", "", nil))
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Alice", "tag-b", map[string]any{"Tmdb": "42"}))
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Images/Primary", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("person image: status=%d body=%s", rr.Code, rr.Body.String())
			}
			if body := rr.Body.String(); body != "IMG-A" && body != "IMG-B" {
				t.Fatalf("person image body = %q", body)
			}
			missing := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("NoPic")+"/Images/Primary", nil, token)
			if missing.Code != http.StatusNotFound {
				t.Fatalf("missing person image status = %d, want 404; body=%s", missing.Code, missing.Body.String())
			}
			// A missing image is not a permission error.
			if missing.Code == http.StatusForbidden {
				t.Fatalf("missing image was reported as a permission error")
			}
		})
	})

	t.Run("one unreadable server makes the answer incomplete", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Alice", "", map[string]any{"Tmdb": "42"}))
		b := newTaxonomyTestUpstream("b", "user-b")
		b.setPersonFailure(true)
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice"), nil, token)
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("partial person detail status = %d, want 503; body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			if payload["kind"] != "taxonomy-detail-incomplete" || payload["retryable"] != true {
				t.Fatalf("incomplete person detail shape = %#v", payload)
			}
			if rr.Header().Get("X-EIO-Results-Incomplete") != "true" {
				t.Fatalf("incomplete person detail is missing the incomplete header")
			}
		})
	})
}

// TestTaxonomyWorksRespectVisibility covers the person works listing behind the
// person credits route: hidden libraries are excluded before any scan, parental
// filtering applies to the credited items, a server outside the grant scope is
// never scanned, the frozen round keeps page two stable, and an unknown person
// is a 404.
func TestTaxonomyWorksRespectVisibility(t *testing.T) {
	newWorksUpstreams := func() (*taxonomyTestUpstream, *taxonomyTestUpstream) {
		a := newTaxonomyTestUpstream("a", "user-a")
		a.addPerson(taxonomyPersonDTO("person-a", "Alice", "tag-a", map[string]any{"Tmdb": "77"}))
		a.views = []map[string]any{
			{"Id": "lib-a-open", "Name": "A Open", "Type": "CollectionFolder"},
			{"Id": "lib-a-hidden", "Name": "A Hidden", "Type": "CollectionFolder"},
		}
		a.libraryItems = map[string][]map[string]any{
			"lib-a-open": []map[string]any{
				taxonomyWorkItem("open-a", "Open A", "person-a", "PG", 2020),
				taxonomyWorkItem("denied-a", "Denied A", "person-a", "R", 2021),
			},
			"lib-a-hidden": []map[string]any{
				taxonomyWorkItem("hidden-a", "Hidden A", "person-a", "PG", 2022),
			},
		}
		a.rootItems = []map[string]any{
			taxonomyWorkItem("open-a", "Open A", "person-a", "PG", 2020),
			taxonomyWorkItem("denied-a", "Denied A", "person-a", "R", 2021),
			taxonomyWorkItem("hidden-a", "Hidden A", "person-a", "PG", 2022),
		}
		b := newTaxonomyTestUpstream("b", "user-b")
		b.addPerson(taxonomyPersonDTO("person-b", "Alice", "tag-b", map[string]any{"Tmdb": "77"}))
		b.libraryItems = map[string][]map[string]any{
			"lib-b": []map[string]any{taxonomyWorkItem("open-b", "Open B", "person-b", "PG", 2023)},
		}
		b.rootItems = []map[string]any{taxonomyWorkItem("open-b", "Open B", "person-b", "PG", 2023)}
		return a, b
	}

	t.Run("hidden library is excluded before the scan", func(t *testing.T) {
		a, b := newWorksUpstreams()
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			if err := app.HiddenLibraries.SetServerHidden(adminVisibilityUserID, app.Upstream.Clients()[0].ID, []string{"lib-a-hidden"}); err != nil {
				t.Fatalf("SetServerHidden: %v", err)
			}
			before := len(a.itemRequests())
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Credits", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("credits: status=%d body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			names := compatNames(payload)
			if containsString(names, "Hidden A") {
				t.Fatalf("hidden library work leaked into credits: %v", names)
			}
			if !containsString(names, "Open A") || !containsString(names, "Denied A") || !containsString(names, "Open B") {
				t.Fatalf("credits names = %v, want the visible works", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 3)
			requests := a.itemRequests()[before:]
			if len(requests) == 0 {
				t.Fatal("the hidden-library scope was not scanned")
			}
			for _, request := range requests {
				parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid")
				if parent == "lib-a-hidden" {
					t.Fatal("a hidden library was scanned for credits")
				}
				if parent == "" {
					t.Fatal("the hidden-library path fell back to the unscoped root scan")
				}
			}
			for _, request := range b.itemRequests() {
				if parent := firstQueryValue(request.query, "ParentId", "parentId", "parentid"); parent != "" {
					t.Fatalf("server without hidden libraries was scoped to %q", parent)
				}
			}
		})
	})

	t.Run("parental filtering applies to credited works", func(t *testing.T) {
		a, b := newWorksUpstreams()
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			_, token := review23User(t, app)
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Credits", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("restricted credits: status=%d body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			names := compatNames(payload)
			if containsString(names, "Denied A") {
				t.Fatalf("parental-restricted credit leaked: %v", names)
			}
			if !containsString(names, "Open A") || !containsString(names, "Open B") {
				t.Fatalf("restricted credits names = %v", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 3)
		})
	})

	t.Run("a server outside the grant scope is not scanned", func(t *testing.T) {
		a, b := newWorksUpstreams()
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			adminToken := loginTokenAs(t, handler, "admin", "secret")
			serverAID := app.Upstream.Clients()[0].ID
			_, token := compatCreateUser(t, app, handler, adminToken, "bob", []string{serverAID})
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Credits", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("scoped credits: status=%d body=%s", rr.Code, rr.Body.String())
			}
			payload := compatDecode(t, rr.Body.Bytes())
			names := compatNames(payload)
			// 本子测试没有设置隐藏库，服务 A 的三个作品都可见；关键断言是
			// 服务 B 的 Open B 不出现，计数也只反映已授权服务器的可见作品。
			if !containsString(names, "Open A") || !containsString(names, "Denied A") || !containsString(names, "Hidden A") {
				t.Fatalf("scoped credits names = %v", names)
			}
			if containsString(names, "Open B") {
				t.Fatalf("a server outside the grant contributed works: %v", names)
			}
			compatRequireCount(t, payload, "TotalRecordCount", 3)
			if got := b.personRequestCount(); got != 0 {
				t.Fatalf("person resolution queried the ungranted server %d times", got)
			}
			if got := len(b.itemRequests()); got != 0 {
				t.Fatalf("works scan queried the ungranted server %d times", got)
			}
		})
	})

	t.Run("frozen round keeps page two stable", func(t *testing.T) {
		a, b := newWorksUpstreams()
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			first := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Alice")+"/Credits?Limit=2&StartIndex=0", nil, token)
			if first.Code != http.StatusOK {
				t.Fatalf("credits page one: status=%d body=%s", first.Code, first.Body.String())
			}
			firstPayload := compatDecode(t, first.Body.Bytes())
			compatRequireCount(t, firstPayload, "TotalRecordCount", 4)
			roundID, _ := firstPayload["EioBrowseId"].(string)
			if roundID == "" {
				t.Fatalf("credits page carried no frozen round: %s", first.Body.String())
			}
			if got := len(compatNames(firstPayload)); got != 2 {
				t.Fatalf("credits page one names = %v", compatNames(firstPayload))
			}
			scans := len(a.itemRequests()) + len(b.itemRequests())
			second := doJSONRequest(t, handler, http.MethodGet,
				taxonomyTestEscape("Alice")+"/Credits?EioBrowseId="+url.QueryEscape(roundID)+"&StartIndex=2&Limit=2", nil, token)
			if second.Code != http.StatusOK {
				t.Fatalf("credits page two: status=%d body=%s", second.Code, second.Body.String())
			}
			secondPayload := compatDecode(t, second.Body.Bytes())
			compatRequireCount(t, secondPayload, "TotalRecordCount", 4)
			if got := len(compatNames(secondPayload)); got != 2 {
				t.Fatalf("credits page two names = %v", compatNames(secondPayload))
			}
			if got := len(a.itemRequests()) + len(b.itemRequests()); got != scans {
				t.Fatalf("credits page two re-scanned the upstreams: %d -> %d", scans, got)
			}
		})
	})

	t.Run("shared taxonomy filter seam translates per server", func(t *testing.T) {
		a := newTaxonomyTestUpstream("a", "user-a")
		serverA := a.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL), func(app *App, handler http.Handler) {
			serverAID := app.Upstream.Clients()[0].ID
			genreID := app.IDStore.GetOrCreateVirtualID("genre-a", serverAID)
			personID := app.IDStore.GetOrCreateVirtualID("person-a", serverAID)
			query := url.Values{"GenreIds": []string{genreID}, "PersonIds": []string{personID}}
			translated, ok := app.translateTaxonomyFilterQuery(query, serverAID)
			if !ok {
				t.Fatalf("own taxonomy filter was not translatable: %#v", query)
			}
			if got := translated.Get("GenreIds"); got != "genre-a" {
				t.Fatalf("GenreIds = %q, want genre-a", got)
			}
			if got := translated.Get("PersonIds"); got != "person-a" {
				t.Fatalf("PersonIds = %q, want person-a", got)
			}
			// A filter owned by another server must skip this server, never be
			// sent upstream without the filter.
			if _, ok := app.translateTaxonomyFilterQuery(query, "not-a-server"); ok {
				t.Fatalf("a foreign taxonomy filter was reported translatable")
			}
		})
	})

	t.Run("unknown person is a 404", func(t *testing.T) {
		a, b := newWorksUpstreams()
		serverA, serverB := a.start(t), b.start(t)
		withTempAppConfig(t, compatAppConfig("Compat Server", 15000, serverA.URL, serverB.URL), func(app *App, handler http.Handler) {
			token := loginTokenAs(t, handler, "admin", "secret")
			rr := doJSONRequest(t, handler, http.MethodGet, taxonomyTestEscape("Nobody")+"/Credits", nil, token)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("unknown person credits status = %d, want 404; body=%s", rr.Code, rr.Body.String())
			}
			if payload := compatDecode(t, rr.Body.Bytes()); payload["kind"] != "taxonomy-detail-not-found" {
				t.Fatalf("unknown person credits kind = %v", payload["kind"])
			}
		})
	})
}
