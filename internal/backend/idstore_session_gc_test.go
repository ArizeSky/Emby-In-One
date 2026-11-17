package backend

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ageSessionMapping pushes one mapping into the past, in memory and on disk, the
// way a play attempt looks after the client moved on.
func ageSessionMapping(t testing.TB, store *IDStore, virtualID string, age time.Duration) {
	t.Helper()
	past := time.Now().Add(-age).Unix()
	store.mu.Lock()
	entry, ok := store.virtualToOriginal[virtualID]
	if !ok {
		store.mu.Unlock()
		t.Fatalf("no live mapping for %s", virtualID)
	}
	entry.lastSeen.Store(past)
	entry.lastSeenPersisted = past
	store.mu.Unlock()
	if err := store.DB().writeParams(`UPDATE id_mappings SET last_seen = ? WHERE virtual_id = ?`, past, virtualID); err != nil {
		t.Fatalf("age %s: %v", virtualID, err)
	}
}

// storedMappingKind reads the durable life cycle of one mapping.
func storedMappingKind(t testing.TB, store *IDStore, virtualID string) (string, int64) {
	t.Helper()
	var kind string
	var lastSeen int64
	err := store.DB().withReadLock(func() error {
		stmt, err := store.DB().prepare(`SELECT kind, last_seen FROM id_mappings WHERE virtual_id = ?`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(virtualID); err != nil {
			return err
		}
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		if !hasRow {
			return fmt.Errorf("no id_mappings row for %s", virtualID)
		}
		kind, lastSeen = stmt.columnText(0), stmt.columnInt64(1)
		return nil
	})
	if err != nil {
		t.Fatalf("read mapping %s: %v", virtualID, err)
	}
	return kind, lastSeen
}

func TestCleanupSessionMappingsReclaimsOnlyIdleSessions(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	assertSessionGCRangeIndex(t, store)
	itemID := store.GetOrCreateVirtualID("item-1", "server-a")
	sessionA := store.GetOrCreateSessionVirtualID("session-1", "server-a")
	sessionB := store.GetOrCreateSessionVirtualID("session-2", "server-a")

	if kind, _ := storedMappingKind(t, store, sessionA); kind != idKindSession {
		t.Fatalf("session mapping stored as %q, want %q", kind, idKindSession)
	}
	if kind, _ := storedMappingKind(t, store, itemID); kind != idKindResource {
		t.Fatalf("item mapping stored as %q, want %q", kind, idKindResource)
	}

	ageSessionMapping(t, store, sessionA, 2*sessionMappingTTL)
	ageSessionMapping(t, store, sessionB, 2*sessionMappingTTL)
	// The item row is as old as the sessions; it must still not be a candidate.
	if err := store.DB().writeParams(`UPDATE id_mappings SET last_seen = 1 WHERE virtual_id = ?`, itemID); err != nil {
		t.Fatalf("age item mapping: %v", err)
	}

	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed %d mappings, want 2", removed)
	}
	if store.ResolveVirtualID(sessionA) != nil || store.ResolveVirtualID(sessionB) != nil {
		t.Fatal("reclaimed session mappings still resolve in memory")
	}
	if store.ResolveVirtualID(itemID) == nil {
		t.Fatal("resource mapping was reclaimed")
	}
	if got := countIDMappingRows(t, store); got != 1 {
		t.Fatalf("id_mappings holds %d rows, want 1", got)
	}

	// The removal is durable: the rows must not come back with the next process.
	restarted := openIDStoreAt(t, dir)
	if restarted.ResolveVirtualID(sessionA) != nil || restarted.ResolveVirtualID(sessionB) != nil {
		t.Fatal("reclaimed session mappings survived a restart")
	}
	if restarted.ResolveVirtualID(itemID) == nil {
		t.Fatal("resource mapping did not survive a restart")
	}
}

func TestCleanupSessionMappingsKeepsLiveSessions(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	session := store.GetOrCreateSessionVirtualID("session-live", "server-a")

	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed %d live session mappings, want 0", removed)
	}
	if store.ResolveVirtualID(session) == nil {
		t.Fatal("live session mapping was reclaimed")
	}
}

// A play attempt can hold one session ID for hours: the row keeps the mint time
// while every resolve only touches memory. The collector must record that use
// instead of treating the row as idle.
func TestCleanupSessionMappingsRefreshesRowOfSessionInUse(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	session := store.GetOrCreateSessionVirtualID("session-active", "server-a")

	store.mu.Lock()
	entry := store.virtualToOriginal[session]
	entry.lastSeenPersisted = 1
	store.mu.Unlock()
	if err := store.DB().writeParams(`UPDATE id_mappings SET last_seen = 1 WHERE virtual_id = ?`, session); err != nil {
		t.Fatalf("age the durable row: %v", err)
	}

	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed %d mappings of a session still in use, want 0", removed)
	}
	if _, lastSeen := storedMappingKind(t, store, session); lastSeen < time.Now().Add(-time.Hour).Unix() {
		t.Fatalf("durable last_seen %d was not refreshed for a session in use", lastSeen)
	}
}

// The same upstream string can be a session now and an item later. Once a resource
// references it, it must never be reclaimed — in memory or on disk.
func TestCleanupSessionMappingsKeepsPromotedMapping(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	session := store.GetOrCreateSessionVirtualID("shared-value", "server-a")
	if promoted := store.GetOrCreateVirtualID("shared-value", "server-a"); promoted != session {
		t.Fatalf("resource reference minted a second virtual ID (%s != %s)", promoted, session)
	}
	if kind, _ := storedMappingKind(t, store, session); kind != idKindResource {
		t.Fatalf("promoted mapping stored as %q, want %q", kind, idKindResource)
	}

	ageSessionMapping(t, store, session, 2*sessionMappingTTL)
	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 0 {
		t.Fatalf("reclaimed %d promoted mappings, want 0", removed)
	}

	restarted := openIDStoreAt(t, dir)
	if restarted.ResolveVirtualID(session) == nil {
		t.Fatal("promoted mapping did not survive a restart")
	}
}

func TestResolveVirtualIDTouchesSessionLastSeen(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	session := store.GetOrCreateSessionVirtualID("session-touch", "server-a")

	store.mu.Lock()
	store.virtualToOriginal[session].lastSeen.Store(0)
	store.mu.Unlock()

	if store.ResolveVirtualID(session) == nil {
		t.Fatal("session mapping did not resolve")
	}
	store.mu.RLock()
	touched := store.virtualToOriginal[session].lastSeen.Load()
	store.mu.RUnlock()
	if touched == 0 {
		t.Fatal("resolving a session mapping did not refresh its last_seen")
	}
}

// The rewriter is the only production mint site for sessions: a response must mark
// SessionId/PlaySessionId as session mappings and leave item IDs as resources.
func TestRewriteResponseIDsMintsSessionKind(t *testing.T) {
	store := openIDStoreAt(t, t.TempDir())
	payload := map[string]any{
		"Id":            "item-1",
		"SessionId":     "session-upstream",
		"PlaySessionId": "play-session-upstream",
	}
	rewriteResponseIDs(payload, "server-a", store, "proxy-server", "")

	sessionID, _ := payload["SessionId"].(string)
	playSessionID, _ := payload["PlaySessionId"].(string)
	itemID, _ := payload["Id"].(string)
	for name, virtualID := range map[string]string{"SessionId": sessionID, "PlaySessionId": playSessionID} {
		if virtualID == "" {
			t.Fatalf("%s was not rewritten", name)
		}
		if kind, _ := storedMappingKind(t, store, virtualID); kind != idKindSession {
			t.Fatalf("%s mapping stored as %q, want %q", name, kind, idKindSession)
		}
	}
	if kind, _ := storedMappingKind(t, store, itemID); kind != idKindResource {
		t.Fatalf("item mapping stored as %q, want %q", kind, idKindResource)
	}
}

// A database written before the life cycle existed has to gain the columns, keep
// its rows as resource mappings, and collect only what it mints from then on.
func TestIDMappingLifecycleColumnsMigrateExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := openSQLite(filepath.Join(dir, "mappings.db"))
	if err != nil {
		t.Fatalf("openSQLite: %v", err)
	}
	if err := db.exec(`
		CREATE TABLE id_mappings (
			virtual_id TEXT PRIMARY KEY,
			original_id TEXT NOT NULL,
			server_id TEXT NOT NULL
		);
		INSERT INTO id_mappings (virtual_id, original_id, server_id) VALUES ('virt-old', 'orig-old', 'server-a');
	`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := closeSQLite(db); err != nil {
		t.Fatalf("close legacy database: %v", err)
	}

	store := openIDStoreAt(t, dir)
	assertSessionGCRangeIndex(t, store)
	for _, column := range []string{"kind", "last_seen"} {
		has, err := tableHasColumn(store.DB(), "id_mappings", column)
		if err != nil || !has {
			t.Fatalf("id_mappings.%s missing after the upgrade (err=%v)", column, err)
		}
	}
	legacy := store.ResolveVirtualID("virt-old")
	if legacy == nil || legacy.OriginalID != "orig-old" {
		t.Fatal("the pre-existing row did not survive the upgrade")
	}
	if kind, _ := storedMappingKind(t, store, "virt-old"); kind != idKindResource {
		t.Fatalf("pre-existing row stored as %q, want %q", kind, idKindResource)
	}

	session := store.GetOrCreateSessionVirtualID("session-new", "server-a")
	ageSessionMapping(t, store, session, 2*sessionMappingTTL)
	removed, err := store.CleanupSessionMappings(0)
	if err != nil {
		t.Fatalf("CleanupSessionMappings: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d mappings, want 1", removed)
	}
	if store.ResolveVirtualID("virt-old") == nil {
		t.Fatal("the pre-existing resource row was reclaimed")
	}
}

// The periodic collector must search the bounded session timestamp index, even
// when old installations contain hundreds of thousands of permanent identities.
func assertSessionGCRangeIndex(t *testing.T, store *IDStore) {
	t.Helper()
	err := store.DB().withReadLock(func() error {
		stmt, err := store.DB().prepare("EXPLAIN QUERY PLAN " + sqliteStaleSessionMappings)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(time.Now().Unix(), sessionMappingGCBatch); err != nil {
			return err
		}
		var plans []string
		for {
			row, err := stmt.step()
			if err != nil {
				return err
			}
			if !row {
				break
			}
			plans = append(plans, stmt.columnText(3))
		}
		plan := strings.Join(plans, "; ")
		if !strings.Contains(plan, "SEARCH id_mappings USING INDEX idx_session_last_seen") {
			t.Errorf("session GC must use the timestamp range index, plan=%s", plan)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIDStoreDropsRedundantAdditionalInstanceIndex(t *testing.T) {
	dir := t.TempDir()
	store := openIDStoreAt(t, dir)
	id := store.GetOrCreateVirtualID("film-a", "srv-a")
	store.AssociateAdditionalInstance(id, "film-b", "srv-b")
	if err := store.DB().exec(`CREATE INDEX idx_additional_virtual ON id_additional_instances(virtual_id)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openIDStoreAt(t, dir)
	if err := reopened.DB().withReadLock(func() error {
		stmt, err := reopened.DB().prepare(`SELECT 1 FROM sqlite_schema WHERE type='index' AND name='idx_additional_virtual'`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		row, err := stmt.step()
		if row {
			t.Error("redundant prefix index survived the upgrade")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	resolved := reopened.ResolveVirtualID(id)
	if resolved == nil || resolved.OriginalID != "film-a" || len(resolved.OtherInstances) != 1 || resolved.OtherInstances[0].OriginalID != "film-b" {
		t.Fatalf("index migration lost multi-instance identity: %+v", resolved)
	}
	// Dropping the secondary prefix index must leave the covering UNIQUE index intact.
	if err := reopened.DB().writeParams(sqliteInsertAdditionalInstance, id, "film-b", "srv-b"); err != nil {
		t.Fatal(err)
	}
	if err := reopened.DB().withReadLock(func() error {
		stmt, err := reopened.DB().prepare(`SELECT count(*) FROM id_additional_instances WHERE virtual_id=?`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		if err := stmt.bindAll(id); err != nil {
			return err
		}
		_, err = stmt.step()
		if err == nil && stmt.columnInt64(0) != 1 {
			t.Error("additional instance uniqueness was lost")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
