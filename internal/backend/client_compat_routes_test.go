package backend

// Handler regressions for the fixed-path client compatibility entries
// (execution package A step 1): /Users/Me and the administrator-only
// /Users/{Query,Prefixes,ItemAccess,CopyDataOptions} and /Items/Intros. Every
// assertion is made through App.Handler() against the two synthetic upstreams of
// client_compat_fixture_test.go, and the local entries are proven to cause zero
// upstream traffic.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestClientCompatFixedUserRoutes(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		before := f.upstreamHits()

		// GET /Users/Me describes the authenticated account, not the
		// administrator and not a path value.
		rr := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Me", f.userToken, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("/Users/Me status = %d, body=%s", rr.Code, rr.Body.String())
		}
		payload := compatDecode(t, rr.Body.Bytes())
		if got := payload["Id"]; got != f.user.ID {
			t.Fatalf("/Users/Me Id = %#v, want %q", got, f.user.ID)
		}
		if got := payload["Name"]; got != f.user.Username {
			t.Fatalf("/Users/Me Name = %#v, want %q", got, f.user.Username)
		}
		policy, _ := payload["Policy"].(map[string]any)
		if policy == nil || policy["IsAdministrator"] == true {
			t.Fatalf("/Users/Me must not describe an administrator: %#v", payload)
		}

		// The same entry keeps working behind the /emby compatibility prefix.
		prefixed := doClientCompatRequest(t, f.handler, http.MethodGet, "/emby/Users/Me", f.userToken, nil)
		if prefixed.Code != http.StatusOK {
			t.Fatalf("/emby/Users/Me status = %d, body=%s", prefixed.Code, prefixed.Body.String())
		}
		if got := compatDecode(t, prefixed.Body.Bytes())["Id"]; got != f.user.ID {
			t.Fatalf("/emby/Users/Me Id = %#v, want %q", got, f.user.ID)
		}

		// The administrator's own object comes from the same constructor the
		// generic user route uses.
		adminRR := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Me", f.adminToken, nil)
		if adminRR.Code != http.StatusOK {
			t.Fatalf("admin /Users/Me status = %d", adminRR.Code)
		}
		adminPayload := compatDecode(t, adminRR.Body.Bytes())
		if got := adminPayload["Id"]; got != f.app.Auth.ProxyUserID() {
			t.Fatalf("admin /Users/Me Id = %#v, want %q", got, f.app.Auth.ProxyUserID())
		}

		// No credential: 401 from requireAuth, still without upstream traffic.
		anonymous := doJSONRequest(t, f.handler, http.MethodGet, "/Users/Me", nil, "")
		if anonymous.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous /Users/Me status = %d, want 401", anonymous.Code)
		}

		// A trailing segment is not the fixed entry. For a regular user the
		// fallback policy refuses it outright, so "Me/Extra" can never be read
		// as a user identity or forwarded upstream.
		trailing := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Me/Extra", f.userToken, nil)
		if trailing.Code == http.StatusOK {
			t.Fatalf("/Users/Me/Extra unexpectedly succeeded: %s", trailing.Body.String())
		}
		if hits := f.upstreamHits(); hits != before {
			t.Fatalf("fixed user entries caused %d upstream request(s), want 0", hits-before)
		}
	})
}

func TestClientCompatAdminUserSurfaces(t *testing.T) {
	withClientCompatFixture(t, 5000, func(f *compatClientFixture) {
		// The management surface is not reachable for a regular account.
		for _, target := range []string{
			"/Users/Query",
			"/Users/Prefixes",
			"/Users/ItemAccess?ItemId=" + strings.Repeat("0", 32),
			"/Users/CopyDataOptions",
			"/Items/Intros",
		} {
			rr := doClientCompatRequest(t, f.handler, http.MethodGet, target, f.userToken, nil)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("user GET %s status = %d, want 403", target, rr.Code)
			}
		}

		before := f.upstreamHits()

		// /Users/Query lists the local accounts: the administrator plus the two
		// fixture users, sorted by name.
		queryRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/Query?SortBy=SortName&SortOrder=Ascending&Limit=10", f.adminToken, nil)
		if queryRR.Code != http.StatusOK {
			t.Fatalf("/Users/Query status = %d, body=%s", queryRR.Code, queryRR.Body.String())
		}
		queryPayload := compatDecode(t, queryRR.Body.Bytes())
		items, _ := queryPayload["Items"].([]any)
		if len(items) != 3 {
			t.Fatalf("/Users/Query items = %d, want 3 (%#v)", len(items), queryPayload)
		}
		if total, ok := numericInt(queryPayload["TotalRecordCount"]); !ok || total != 3 {
			t.Fatalf("/Users/Query TotalRecordCount = %#v, want 3", queryPayload["TotalRecordCount"])
		}
		first, _ := items[0].(map[string]any)
		if first == nil || first["Name"] != "admin" {
			t.Fatalf("first sorted account = %#v, want admin", items[0])
		}

		// Disabled filtering is validated and applied locally; the fixture has
		// no disabled account.
		disabled := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Query?IsDisabled=true", f.adminToken, nil)
		if disabled.Code != http.StatusOK {
			t.Fatalf("IsDisabled query status = %d", disabled.Code)
		}
		if disabledItems, _ := compatDecode(t, disabled.Body.Bytes())["Items"].([]any); len(disabledItems) != 0 {
			t.Fatalf("IsDisabled=true returned %d account(s), want 0", len(disabledItems))
		}

		// Pagination keeps the unpaged total and a stable page.
		paged := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Query?StartIndex=1&Limit=1", f.adminToken, nil)
		pagedPayload := compatDecode(t, paged.Body.Bytes())
		pagedItems, _ := pagedPayload["Items"].([]any)
		if len(pagedItems) != 1 {
			t.Fatalf("paged /Users/Query items = %d, want 1", len(pagedItems))
		}
		if total, ok := numericInt(pagedPayload["TotalRecordCount"]); !ok || total != 3 {
			t.Fatalf("paged /Users/Query TotalRecordCount = %#v, want 3", pagedPayload["TotalRecordCount"])
		}
		if start, ok := numericInt(pagedPayload["StartIndex"]); !ok || start != 1 {
			t.Fatalf("paged /Users/Query StartIndex = %#v, want 1", pagedPayload["StartIndex"])
		}

		// A filter the local store cannot evaluate is refused instead of
		// silently returning the whole list.
		unsupported := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Query?LastActivityDate=1", f.adminToken, nil)
		if unsupported.Code != http.StatusBadRequest {
			t.Fatalf("unsupported /Users/Query filter status = %d, want 400", unsupported.Code)
		}

		// Prefixes group the local account names.
		prefixRR := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/Prefixes", f.adminToken, nil)
		if prefixRR.Code != http.StatusOK {
			t.Fatalf("/Users/Prefixes status = %d", prefixRR.Code)
		}
		var prefixes []any
		if err := json.Unmarshal(prefixRR.Body.Bytes(), &prefixes); err != nil {
			t.Fatalf("decode prefixes: %v", err)
		}
		names := make(map[string]bool, len(prefixes))
		for _, raw := range prefixes {
			entry, _ := raw.(map[string]any)
			if entry == nil {
				t.Fatalf("prefix entry is not an object: %#v", raw)
			}
			name, _ := entry["Name"].(string)
			names[name] = true
		}
		for _, want := range []string{"A", "U"} {
			if !names[want] {
				t.Fatalf("/Users/Prefixes = %#v, missing %q", names, want)
			}
		}

		// Missing capabilities are refused explicitly instead of letting the
		// literal path be read as an account ID.
		copyRR := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/CopyDataOptions", f.adminToken, nil)
		if copyRR.Code != http.StatusNotImplemented {
			t.Fatalf("/Users/CopyDataOptions status = %d, want 501", copyRR.Code)
		}
		introsRR := doClientCompatRequest(t, f.handler, http.MethodGet, "/Items/Intros", f.adminToken, nil)
		if introsRR.Code != http.StatusNotImplemented {
			t.Fatalf("global /Items/Intros status = %d, want 501", introsRR.Code)
		}

		// ItemAccess requires the item, answers 404 for an unknown item and
		// resolves a known one from confirmed metadata.
		missingItem := doClientCompatRequest(t, f.handler, http.MethodGet, "/Users/ItemAccess", f.adminToken, nil)
		if missingItem.Code != http.StatusBadRequest {
			t.Fatalf("/Users/ItemAccess without ItemId status = %d, want 400", missingItem.Code)
		}
		unknownItem := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/ItemAccess?ItemId="+strings.Repeat("0", 32), f.adminToken, nil)
		if unknownItem.Code != http.StatusNotFound {
			t.Fatalf("/Users/ItemAccess unknown item status = %d, want 404", unknownItem.Code)
		}

		itemVirtual := f.app.IDStore.GetOrCreateVirtualID("item-1", f.serverA)
		f.upstreamA.addItem("item-1", map[string]any{"Name": "Episode One", "Type": "Episode", "OfficialRating": "PG"})
		accessRR := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/ItemAccess?ItemId="+itemVirtual, f.adminToken, nil)
		if accessRR.Code != http.StatusOK {
			t.Fatalf("/Users/ItemAccess status = %d, body=%s", accessRR.Code, accessRR.Body.String())
		}
		var access []any
		if err := json.Unmarshal(accessRR.Body.Bytes(), &access); err != nil {
			t.Fatalf("decode item access: %v", err)
		}
		if len(access) != 3 {
			t.Fatalf("item access entries = %d, want 3 (%s)", len(access), accessRR.Body.String())
		}
		accessByUser := make(map[string]bool, len(access))
		for _, raw := range access {
			entry, _ := raw.(map[string]any)
			userID, _ := entry["UserId"].(string)
			hasAccess, _ := entry["HasAccess"].(bool)
			accessByUser[userID] = hasAccess
		}
		if !accessByUser[f.user.ID] || !accessByUser[f.other.ID] {
			t.Fatalf("item access = %#v, every granted account must have access", accessByUser)
		}

		// A hidden-library configuration makes per-item access unprovable: the
		// handler refuses instead of guessing.
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, []string{"library-hidden"}); err != nil {
			t.Fatalf("hide library: %v", err)
		}
		indeterminate := doClientCompatRequest(t, f.handler, http.MethodGet,
			"/Users/ItemAccess?ItemId="+itemVirtual, f.adminToken, nil)
		if indeterminate.Code != http.StatusNotImplemented {
			t.Fatalf("/Users/ItemAccess with hidden libraries status = %d, want 501", indeterminate.Code)
		}
		if err := f.app.HiddenLibraries.SetServerHidden(f.user.ID, f.serverA, nil); err != nil {
			t.Fatalf("clear hidden library: %v", err)
		}

		// All of the above was answered locally.
		if hits := f.upstreamHits(); hits != before+1 {
			// ItemAccess legitimately reads the item metadata once; everything
			// else must add nothing.
			t.Fatalf("admin user surfaces caused %d upstream request(s), want 1", hits-before)
		}
	})
}
