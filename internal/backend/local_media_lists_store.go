package backend

// Proxy-local media lists (execution package H): personal playlists and the
// administrator-managed shared collections.
//
// The proxy aggregates several upstream Emby servers, so a single upstream
// cannot hold another upstream's item: a playlist/collection that mixes copies
// from two servers has no physical container anywhere. The container therefore
// lives in the shared SQLite database owned by IDStore, and its members are the
// virtual IDs the rest of the proxy already resolves and authorizes. This file is
// the persistence layer only: it owns no network calls, no user identity and no
// visibility decision. The routes resolve current grants before calling here, and
// every mutation re-checks the list revision inside the write transaction so a
// request that based its decision on a stale member set cannot commit it.
//
// revision is the list's optimistic-concurrency clock: it starts at 1 and every
// committed member/name change increments it exactly once, even when one request
// changes many members. A page frozen at revision N is only reused while the
// list still is at revision N; anything else means the reader must refresh
// instead of seeing a member set that moved under it.

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// localMediaListKindPlaylist is a private list owned by one local account.
	localMediaListKindPlaylist = "playlist"
	// localMediaListKindCollection is an administrator-managed shared container.
	// It has no single owner: deleting one local account must not delete a
	// collection the whole server reads.
	localMediaListKindCollection = "collection"

	// The random ID namespace is recognisable and cannot collide with an
	// upstream ID: resource virtual IDs are 32 lower-case hex characters and
	// playback/handoff capabilities use their own eio_* prefixes.
	localPlaylistIDPrefix    = "eio_pl_"
	localCollectionIDPrefix  = "eio_box_"
	localMediaListEntryIDPre = "eio_pli_"

	// localMediaListMaxNameRunes bounds the user-supplied name. Emby's own
	// playlist names are short; the bound only prevents an unbounded row.
	localMediaListMaxNameRunes = 200
	// localMediaListMaxMembersPerWrite bounds one create/add batch so a client
	// cannot put an unbounded SQL transaction behind one request.
	localMediaListMaxMembersPerWrite = 500
	// localMediaListMaxEntryIDBatch bounds the entry IDs one remove request may
	// name. It is the same order as the add cap.
	localMediaListMaxEntryIDBatch = 500
)

// Store errors. Routes classify them with errors.Is instead of parsing
// messages, so an unexpected SQLite failure stays a 503 while a revision race is
// the documented 409.
var (
	// ErrLocalMediaListUnavailable means the store is nil or the shared database
	// handle is gone.
	ErrLocalMediaListUnavailable = errors.New("local media lists: store unavailable")
	// ErrLocalMediaListNotFound covers both an unknown list and a list of another
	// kind/owner: private containers stay indistinguishable from unknown ones.
	ErrLocalMediaListNotFound = errors.New("local media lists: list not found")
	// ErrLocalMediaListConflict means the caller's revision snapshot is stale.
	ErrLocalMediaListConflict = errors.New("local media lists: revision conflict")
	// ErrLocalMediaListInvalid means the request itself is unacceptable (empty
	// name, unsupported media type, entry that does not belong to the list, move
	// index out of range, ...).
	ErrLocalMediaListInvalid = errors.New("local media lists: invalid request")
)

// localMediaList is one container row without its members.
type localMediaList struct {
	ID        string
	Kind      string
	OwnerID   string
	Name      string
	MediaType string
	Revision  int64
	CreatedAt int64 // Unix milliseconds
	UpdatedAt int64 // Unix milliseconds
}

// localMediaListEntry is one member of a container. The ID is the
// PlaylistItemId the client uses to move/remove that occurrence; the same
// upstream item may legitimately appear several times in a personal playlist.
type localMediaListEntry struct {
	ID            string
	ListID        string
	ItemVirtualID string
	Ordinal       int64
}

// localMediaListSnapshot is one consistent read of a container: the list row and
// every member in display order. It is the unit a read handler pages over.
type localMediaListSnapshot struct {
	List    localMediaList
	Entries []localMediaListEntry
}

// localMediaListsStore persists local playlists/collections on the shared
// IDStore-owned SQLite handle. It never opens, closes or reconfigures that
// handle; the lock order is only sqliteDB.mu and every multi-statement write runs
// through withWriteTx.
type localMediaListsStore struct {
	db     *sqliteDB
	logger *Logger
}

// localMediaListsSchema creates both tables on an existing database. CREATE
// TABLE IF NOT EXISTS is what makes an old mappings.db gain the feature on the
// next start without a migration step.
const localMediaListsSchema = `
CREATE TABLE IF NOT EXISTS local_media_lists (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    owner_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    media_type TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_local_media_lists_owner_kind ON local_media_lists(owner_id, kind);
CREATE TABLE IF NOT EXISTS local_media_list_entries (
    id TEXT PRIMARY KEY,
    list_id TEXT NOT NULL,
    item_virtual_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_local_media_list_entries_order ON local_media_list_entries(list_id, ordinal);
`

// newLocalMediaListsStore initializes the two tables on the shared database. A
// failure disables local playlists/collections but must not take the rest of the
// application down; NewApp logs it and keeps the pointer nil.
func newLocalMediaListsStore(db *sqliteDB, logger *Logger) (*localMediaListsStore, error) {
	if db == nil {
		return nil, ErrLocalMediaListUnavailable
	}
	if err := db.withWriteTx(func() error { return db.exec(localMediaListsSchema) }); err != nil {
		return nil, fmt.Errorf("local media lists schema: %w", err)
	}
	return &localMediaListsStore{db: db, logger: logger}, nil
}

// ensureAvailable is a nil-receiver-safe guard so every public method can be
// called from a minimal App that has no shared database.
func (s *localMediaListsStore) ensureAvailable() error {
	if s == nil || s.db == nil {
		return ErrLocalMediaListUnavailable
	}
	return nil
}

func validLocalMediaListKind(kind string) bool {
	return kind == localMediaListKindPlaylist || kind == localMediaListKindCollection
}

// localMediaListKindForID maps an ID namespace to its container kind. An ID
// outside the namespaces is never a local container, so callers can use this as
// a cheap pre-check before touching the database.
func localMediaListKindForID(id string) string {
	switch {
	case strings.HasPrefix(id, localPlaylistIDPrefix):
		return localMediaListKindPlaylist
	case strings.HasPrefix(id, localCollectionIDPrefix):
		return localMediaListKindCollection
	}
	return ""
}

// isLocalMediaListContainerID reports whether id is in a local-container
// namespace. It does not prove the container exists; a bogus prefixed ID is
// simply unknown, never an upstream item.
func isLocalMediaListContainerID(id string) bool {
	return localMediaListKindForID(id) != ""
}

func newLocalMediaListID(kind string) string {
	switch kind {
	case localMediaListKindPlaylist:
		return localPlaylistIDPrefix + randomHex(12)
	case localMediaListKindCollection:
		return localCollectionIDPrefix + randomHex(12)
	}
	return localPlaylistIDPrefix + randomHex(12)
}

func newLocalMediaListEntryID() string {
	return localMediaListEntryIDPre + randomHex(12)
}

// normaliseLocalMediaListName trims and bounds the user-supplied name.
func normaliseLocalMediaListName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("%w: playlist/collection name is required", ErrLocalMediaListInvalid)
	}
	if utf8.RuneCountInString(trimmed) > localMediaListMaxNameRunes {
		return "", fmt.Errorf("%w: name is too long", ErrLocalMediaListInvalid)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: name contains an invalid character", ErrLocalMediaListInvalid)
	}
	return trimmed, nil
}

// normaliseLocalMediaListMediaType accepts the two Emby playlist media types.
// An empty value keeps "unspecified"; the upstream list type is not invented.
func normaliseLocalMediaListMediaType(mediaType string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "":
		return "", nil
	case "audio":
		return "Audio", nil
	case "video":
		return "Video", nil
	default:
		return "", fmt.Errorf("%w: unsupported media type %q", ErrLocalMediaListInvalid, mediaType)
	}
}

// normaliseLocalMediaListMemberIDs validates the shape of one write batch while
// keeping the caller's order and duplicates: a personal playlist may contain the
// same item twice, and each occurrence gets its own entry ID.
func normaliseLocalMediaListMemberIDs(itemIDs []string) ([]string, error) {
	if len(itemIDs) > localMediaListMaxMembersPerWrite {
		return nil, fmt.Errorf("%w: too many members in one request", ErrLocalMediaListInvalid)
	}
	out := make([]string, 0, len(itemIDs))
	for _, raw := range itemIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("%w: empty member id", ErrLocalMediaListInvalid)
		}
		out = append(out, id)
	}
	return out, nil
}

func normaliseLocalMediaListEntryIDs(entryIDs []string) ([]string, error) {
	if len(entryIDs) == 0 {
		return nil, fmt.Errorf("%w: no entry ids", ErrLocalMediaListInvalid)
	}
	if len(entryIDs) > localMediaListMaxEntryIDBatch {
		return nil, fmt.Errorf("%w: too many entry ids in one request", ErrLocalMediaListInvalid)
	}
	seen := make(map[string]bool, len(entryIDs))
	out := make([]string, 0, len(entryIDs))
	for _, raw := range entryIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("%w: empty entry id", ErrLocalMediaListInvalid)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// Create inserts one container and its initial members in a single transaction.
// Every member is expected to have been authorized by the caller already; a
// failure rolls the whole container back so a create never leaves half a list.
func (s *localMediaListsStore) Create(kind, ownerID, name, mediaType string, itemIDs []string) (*localMediaList, error) {
	if err := s.ensureAvailable(); err != nil {
		return nil, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return nil, fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	cleanName, err := normaliseLocalMediaListName(name)
	if err != nil {
		return nil, err
	}
	cleanMediaType, err := normaliseLocalMediaListMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	normalisedIDs, err := normaliseLocalMediaListMemberIDs(itemIDs)
	if err != nil {
		return nil, err
	}
	if kind == localMediaListKindPlaylist {
		if strings.TrimSpace(ownerID) == "" {
			return nil, fmt.Errorf("%w: playlist owner is required", ErrLocalMediaListInvalid)
		}
	} else {
		// Collections are shared: a single-owner column would tie their lifetime
		// to one local account and lose the container when that account is deleted.
		ownerID = ""
	}
	now := time.Now().UnixMilli()
	list := &localMediaList{
		ID:        newLocalMediaListID(kind),
		Kind:      kind,
		OwnerID:   ownerID,
		Name:      cleanName,
		MediaType: cleanMediaType,
		Revision:  1,
		CreatedAt: now,
		UpdatedAt: now,
	}
	err = s.db.withWriteTx(func() error {
		if err := s.db.execParams(`
			INSERT INTO local_media_lists (id, kind, owner_id, name, media_type, revision, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			list.ID, list.Kind, list.OwnerID, list.Name, list.MediaType, list.Revision, list.CreatedAt, list.UpdatedAt,
		); err != nil {
			return err
		}
		for ordinal, itemID := range normalisedIDs {
			if err := insertLocalMediaListEntry(s.db, list.ID, itemID, int64(ordinal)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// Get reads one container with all of its members in display order.
func (s *localMediaListsStore) Get(listID string) (*localMediaListSnapshot, error) {
	if err := s.ensureAvailable(); err != nil {
		return nil, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	var snapshot *localMediaListSnapshot
	err := s.db.withReadLock(func() error {
		list, err := queryLocalMediaList(s.db, listID)
		if err != nil {
			return err
		}
		entries, err := queryLocalMediaListEntries(s.db, listID)
		if err != nil {
			return err
		}
		snapshot = &localMediaListSnapshot{List: *list, Entries: entries}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

// GetList reads only the container row. Detail/visibility decisions that do not
// need the member set use it.
func (s *localMediaListsStore) GetList(listID string) (*localMediaList, error) {
	if err := s.ensureAvailable(); err != nil {
		return nil, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	var list *localMediaList
	err := s.db.withReadLock(func() error {
		found, err := queryLocalMediaList(s.db, listID)
		if err != nil {
			return err
		}
		list = found
		return nil
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// Container reports whether id names an existing local container of the kind its
// namespace promises. An unknown or mismatched row is simply not a container.
func (s *localMediaListsStore) Container(id string) (*localMediaList, bool) {
	kind := localMediaListKindForID(id)
	if kind == "" {
		return nil, false
	}
	list, err := s.GetList(id)
	if err != nil || list.Kind != kind {
		return nil, false
	}
	return list, true
}

// ListsByOwner reads every container of one kind owned by a local account,
// together with its members. Personal list cards and the AddToPlaylistInfo panel
// need the member set to answer membership questions.
func (s *localMediaListsStore) ListsByOwner(ownerID, kind string) ([]localMediaListSnapshot, error) {
	if err := s.ensureAvailable(); err != nil {
		return nil, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	snapshots := []localMediaListSnapshot{}
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(`
			SELECT id, kind, owner_id, name, media_type, revision, created_at, updated_at
			FROM local_media_lists
			WHERE owner_id = ? AND kind = ?
			ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		if err := stmt.bindAll(ownerID, kind); err != nil {
			stmt.finalize()
			return err
		}
		lists := []localMediaList{}
		for {
			hasRow, err := stmt.step()
			if err != nil {
				stmt.finalize()
				return err
			}
			if !hasRow {
				break
			}
			lists = append(lists, scanLocalMediaList(stmt))
		}
		stmt.finalize()
		for _, list := range lists {
			entries, err := queryLocalMediaListEntries(s.db, list.ID)
			if err != nil {
				return err
			}
			snapshots = append(snapshots, localMediaListSnapshot{List: list, Entries: entries})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshots, nil
}

// SnapshotsOfKind reads every container of one kind together with its members in
// display order. Shared collections have no owner row, so they cannot be read
// through ListsByOwner; directory discovery (H1) needs all of them in one bounded
// read instead of a Get call per container.
func (s *localMediaListsStore) SnapshotsOfKind(kind string) ([]localMediaListSnapshot, error) {
	if err := s.ensureAvailable(); err != nil {
		return nil, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return nil, fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	snapshots := []localMediaListSnapshot{}
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(`
			SELECT id, kind, owner_id, name, media_type, revision, created_at, updated_at
			FROM local_media_lists
			WHERE kind = ?
			ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		if err := stmt.bindAll(kind); err != nil {
			stmt.finalize()
			return err
		}
		lists := []localMediaList{}
		for {
			hasRow, err := stmt.step()
			if err != nil {
				stmt.finalize()
				return err
			}
			if !hasRow {
				break
			}
			lists = append(lists, scanLocalMediaList(stmt))
		}
		stmt.finalize()
		for _, list := range lists {
			entries, err := queryLocalMediaListEntries(s.db, list.ID)
			if err != nil {
				return err
			}
			snapshots = append(snapshots, localMediaListSnapshot{List: list, Entries: entries})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshots, nil
}

// AddEntries appends members in order. It re-checks the list kind/owner and the
// caller's revision inside the transaction, so a batch built from a stale member
// set is refused rather than appended to a list that already moved.
//
// Personal playlists keep duplicates; a collection skips an item whose virtual ID
// is already a member (the alias-family dedupe runs in the route, which alone can
// ask IDStore). The revision grows once for the whole batch, and a no-op batch
// leaves it untouched.
func (s *localMediaListsStore) AddEntries(listID, kind, ownerID string, expectedRevision int64, itemIDs []string) (int, error) {
	if err := s.ensureAvailable(); err != nil {
		return 0, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return 0, fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	normalisedIDs, err := normaliseLocalMediaListMemberIDs(itemIDs)
	if err != nil {
		return 0, err
	}
	if len(normalisedIDs) == 0 {
		return 0, nil
	}
	added := 0
	err = s.db.withWriteTx(func() error {
		list, err := localMediaListForWrite(s.db, listID, kind, ownerID)
		if err != nil {
			return err
		}
		if expectedRevision >= 0 && list.Revision != expectedRevision {
			return ErrLocalMediaListConflict
		}
		entries, err := queryLocalMediaListEntries(s.db, listID)
		if err != nil {
			return err
		}
		nextOrdinal := int64(0)
		if len(entries) > 0 {
			nextOrdinal = entries[len(entries)-1].Ordinal + 1
		}
		present := make(map[string]bool, len(entries))
		for _, entry := range entries {
			present[entry.ItemVirtualID] = true
		}
		for _, itemID := range normalisedIDs {
			if kind == localMediaListKindCollection && present[itemID] {
				continue
			}
			if err := insertLocalMediaListEntry(s.db, listID, itemID, nextOrdinal); err != nil {
				return err
			}
			present[itemID] = true
			nextOrdinal++
			added++
		}
		if added == 0 {
			return nil
		}
		return bumpLocalMediaListRevision(s.db, listID, time.Now().UnixMilli())
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}

// RemoveEntries deletes the named entry occurrences, compacts the remaining
// ordinals and increments the revision once. Every entry must belong to this
// list: an entry ID from another container is an invalid request, not a silent
// no-op, because the client is addressing the wrong container.
func (s *localMediaListsStore) RemoveEntries(listID, kind, ownerID string, expectedRevision int64, entryIDs []string) (int, error) {
	if err := s.ensureAvailable(); err != nil {
		return 0, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return 0, fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	normalisedIDs, err := normaliseLocalMediaListEntryIDs(entryIDs)
	if err != nil {
		return 0, err
	}
	removed := 0
	err = s.db.withWriteTx(func() error {
		list, err := localMediaListForWrite(s.db, listID, kind, ownerID)
		if err != nil {
			return err
		}
		if expectedRevision >= 0 && list.Revision != expectedRevision {
			return ErrLocalMediaListConflict
		}
		entries, err := queryLocalMediaListEntries(s.db, listID)
		if err != nil {
			return err
		}
		present := make(map[string]bool, len(entries))
		for _, entry := range entries {
			present[entry.ID] = true
		}
		for _, entryID := range normalisedIDs {
			if !present[entryID] {
				return fmt.Errorf("%w: entry %s does not belong to this list", ErrLocalMediaListInvalid, entryID)
			}
		}
		for _, entryID := range normalisedIDs {
			if err := s.db.execParams(`DELETE FROM local_media_list_entries WHERE id = ?`, entryID); err != nil {
				return err
			}
			removed++
		}
		if removed == 0 {
			return nil
		}
		if err := compactLocalMediaListEntryOrdinals(s.db, listID); err != nil {
			return err
		}
		return bumpLocalMediaListRevision(s.db, listID, time.Now().UnixMilli())
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// MoveEntry reorders one occurrence. newIndex is the position in the final list,
// so valid values are 0..len(entries)-1; anything else is a client error. An
// entry ID that is not in this container is refused, which is what keeps a move
// from acting across two lists that happen to be paged side by side.
func (s *localMediaListsStore) MoveEntry(listID, kind, ownerID string, expectedRevision int64, entryID string, newIndex int) error {
	if err := s.ensureAvailable(); err != nil {
		return err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	entryID = strings.TrimSpace(entryID)
	if entryID == "" {
		return fmt.Errorf("%w: empty entry id", ErrLocalMediaListInvalid)
	}
	return s.db.withWriteTx(func() error {
		list, err := localMediaListForWrite(s.db, listID, kind, ownerID)
		if err != nil {
			return err
		}
		if expectedRevision >= 0 && list.Revision != expectedRevision {
			return ErrLocalMediaListConflict
		}
		entries, err := queryLocalMediaListEntries(s.db, listID)
		if err != nil {
			return err
		}
		fromIndex := -1
		for index, entry := range entries {
			if entry.ID == entryID {
				fromIndex = index
				break
			}
		}
		if fromIndex < 0 {
			return fmt.Errorf("%w: entry %s does not belong to this list", ErrLocalMediaListInvalid, entryID)
		}
		if newIndex < 0 || newIndex >= len(entries) {
			return fmt.Errorf("%w: new index %d is out of range", ErrLocalMediaListInvalid, newIndex)
		}
		if newIndex == fromIndex {
			return nil
		}
		moved := entries[fromIndex]
		reordered := make([]localMediaListEntry, 0, len(entries))
		reordered = append(reordered, entries[:fromIndex]...)
		reordered = append(reordered, entries[fromIndex+1:]...)
		reordered = append(reordered, localMediaListEntry{})
		copy(reordered[newIndex+1:], reordered[newIndex:])
		reordered[newIndex] = moved
		if err := rewriteLocalMediaListOrdinals(s.db, listID, reordered); err != nil {
			return err
		}
		return bumpLocalMediaListRevision(s.db, listID, time.Now().UnixMilli())
	})
}

// Delete removes one container and every member row in the same transaction.
// Personal playlists are owner-scoped; collections are shared and the route has
// already required an administrator.
func (s *localMediaListsStore) Delete(listID, kind, ownerID string) error {
	if err := s.ensureAvailable(); err != nil {
		return err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if !validLocalMediaListKind(kind) {
		return fmt.Errorf("%w: unknown list kind", ErrLocalMediaListInvalid)
	}
	return s.db.withWriteTx(func() error {
		if _, err := localMediaListForWrite(s.db, listID, kind, ownerID); err != nil {
			return err
		}
		if err := s.db.execParams(`DELETE FROM local_media_list_entries WHERE list_id = ?`, listID); err != nil {
			return err
		}
		return s.db.execParams(`DELETE FROM local_media_lists WHERE id = ?`, listID)
	})
}

// DeleteOwnerPlaylists removes one local account's personal lists and members.
// Administrator-managed collections are deliberately untouched: they belong to
// the server, not to the account that happened to create them.
func (s *localMediaListsStore) DeleteOwnerPlaylists(ownerID string) error {
	if err := s.ensureAvailable(); err != nil {
		return err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if strings.TrimSpace(ownerID) == "" {
		return nil
	}
	return s.db.withWriteTx(func() error {
		if err := s.db.execParams(`
			DELETE FROM local_media_list_entries
			WHERE list_id IN (SELECT id FROM local_media_lists WHERE kind = ? AND owner_id = ?)`,
			localMediaListKindPlaylist, ownerID,
		); err != nil {
			return err
		}
		return s.db.execParams(`DELETE FROM local_media_lists WHERE kind = ? AND owner_id = ?`,
			localMediaListKindPlaylist, ownerID)
	})
}

// PruneMissingEntries removes member rows whose virtual ID no longer resolves to
// any upstream copy. It is called after IDStore.RemoveByServerID (and once at
// startup to converge a crash-interrupted removal): a mapping that survives on
// another server keeps its member reference, and a temporarily offline server
// keeps its mapping, so "offline" never deletes user data. resolve runs outside
// the SQLite locks because it takes the IDStore lock.
func (s *localMediaListsStore) PruneMissingEntries(resolve func(virtualID string) bool) (int, error) {
	if err := s.ensureAvailable(); err != nil {
		return 0, err
	}
	finishRebuildOperation := s.db.beginRebuildOperation()
	defer finishRebuildOperation()
	if resolve == nil {
		return 0, nil
	}
	type entryReference struct{ listID, entryID, virtualID string }
	var references []entryReference
	err := s.db.withReadLock(func() error {
		stmt, err := s.db.prepare(`SELECT list_id, id, item_virtual_id FROM local_media_list_entries`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		for {
			hasRow, err := stmt.step()
			if err != nil {
				return err
			}
			if !hasRow {
				break
			}
			references = append(references, entryReference{
				listID:    stmt.columnText(0),
				entryID:   stmt.columnText(1),
				virtualID: stmt.columnText(2),
			})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	missing := make([]entryReference, 0)
	for _, reference := range references {
		if !resolve(reference.virtualID) {
			missing = append(missing, reference)
		}
	}
	if len(missing) == 0 {
		return 0, nil
	}
	affected := make(map[string]bool, len(missing))
	now := time.Now().UnixMilli()
	err = s.db.withWriteTx(func() error {
		for _, reference := range missing {
			if err := s.db.execParams(`DELETE FROM local_media_list_entries WHERE id = ? AND list_id = ?`,
				reference.entryID, reference.listID); err != nil {
				return err
			}
			affected[reference.listID] = true
		}
		for listID := range affected {
			if err := compactLocalMediaListEntryOrdinals(s.db, listID); err != nil {
				return err
			}
			// The revision bump invalidates any browse round frozen over the old
			// member set.
			if err := bumpLocalMediaListRevision(s.db, listID, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(missing), nil
}

// ————— row-level helpers ————————————————

func scanLocalMediaList(stmt *sqliteStmt) localMediaList {
	return localMediaList{
		ID:        stmt.columnText(0),
		Kind:      stmt.columnText(1),
		OwnerID:   stmt.columnText(2),
		Name:      stmt.columnText(3),
		MediaType: stmt.columnText(4),
		Revision:  stmt.columnInt64(5),
		CreatedAt: stmt.columnInt64(6),
		UpdatedAt: stmt.columnInt64(7),
	}
}

// queryLocalMediaList expects the caller to hold the connection lock (read or
// write transaction).
func queryLocalMediaList(db *sqliteDB, listID string) (*localMediaList, error) {
	stmt, err := db.prepare(`
		SELECT id, kind, owner_id, name, media_type, revision, created_at, updated_at
		FROM local_media_lists WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(listID); err != nil {
		return nil, err
	}
	hasRow, err := stmt.step()
	if err != nil {
		return nil, err
	}
	if !hasRow {
		return nil, ErrLocalMediaListNotFound
	}
	list := scanLocalMediaList(stmt)
	return &list, nil
}

func queryLocalMediaListEntries(db *sqliteDB, listID string) ([]localMediaListEntry, error) {
	stmt, err := db.prepare(`
		SELECT id, list_id, item_virtual_id, ordinal
		FROM local_media_list_entries WHERE list_id = ? ORDER BY ordinal, id`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(listID); err != nil {
		return nil, err
	}
	entries := []localMediaListEntry{}
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		entries = append(entries, localMediaListEntry{
			ID:            stmt.columnText(0),
			ListID:        stmt.columnText(1),
			ItemVirtualID: stmt.columnText(2),
			Ordinal:       stmt.columnInt64(3),
		})
	}
	return entries, nil
}

// localMediaListForWrite reads a container inside a write transaction and
// enforces the kind/owner address. Another account's playlist is reported as
// not found so a private container is indistinguishable from an unknown one.
func localMediaListForWrite(db *sqliteDB, listID, kind, ownerID string) (*localMediaList, error) {
	list, err := queryLocalMediaList(db, listID)
	if err != nil {
		return nil, err
	}
	if list.Kind != kind {
		return nil, ErrLocalMediaListNotFound
	}
	if kind == localMediaListKindPlaylist && list.OwnerID != strings.TrimSpace(ownerID) {
		return nil, ErrLocalMediaListNotFound
	}
	return list, nil
}

func insertLocalMediaListEntry(db *sqliteDB, listID, itemVirtualID string, ordinal int64) error {
	return db.execParams(`
		INSERT INTO local_media_list_entries (id, list_id, item_virtual_id, ordinal)
		VALUES (?, ?, ?, ?)`,
		newLocalMediaListEntryID(), listID, itemVirtualID, ordinal)
}

func bumpLocalMediaListRevision(db *sqliteDB, listID string, now int64) error {
	return db.execParams(`UPDATE local_media_lists SET revision = revision + 1, updated_at = ? WHERE id = ?`, now, listID)
}

// compactLocalMediaListEntryOrdinals rewrites ordinals to 0..n-1 after a removal,
// keeping the relative order stable.
func compactLocalMediaListEntryOrdinals(db *sqliteDB, listID string) error {
	entries, err := queryLocalMediaListEntries(db, listID)
	if err != nil {
		return err
	}
	return rewriteLocalMediaListOrdinals(db, listID, entries)
}

// rewriteLocalMediaListOrdinals writes the ordinal each entry has in the given
// slice. Only differing rows are touched.
func rewriteLocalMediaListOrdinals(db *sqliteDB, listID string, entries []localMediaListEntry) error {
	for index, entry := range entries {
		if entry.ListID != "" && entry.ListID != listID {
			return fmt.Errorf("%w: entry belongs to another list", ErrLocalMediaListInvalid)
		}
		ordinal := int64(index)
		if entry.Ordinal == ordinal && entry.ListID == listID {
			continue
		}
		if err := db.execParams(`UPDATE local_media_list_entries SET ordinal = ? WHERE id = ? AND list_id = ?`,
			ordinal, entry.ID, listID); err != nil {
			return err
		}
	}
	return nil
}

// reconcileLocalMediaListReferences converges local list members whose virtual ID
// no longer resolves to any upstream copy. It runs once at startup (after IDStore
// loaded its durable mappings) and again after a permanent upstream removal, so a
// crash between the two steps converges instead of leaving a permanently blank
// member. A server that is merely offline keeps its mappings and therefore keeps
// every member reference.
func (a *App) reconcileLocalMediaListReferences() error {
	if a == nil || a.LocalMediaLists == nil || a.IDStore == nil {
		return nil
	}
	removed, err := a.LocalMediaLists.PruneMissingEntries(func(virtualID string) bool {
		return a.IDStore.ResolveVirtualID(virtualID) != nil
	})
	if err != nil {
		return err
	}
	if removed > 0 && a.Logger != nil {
		a.Logger.Infof("LocalMediaLists: removed %d member reference(s) with no surviving upstream mapping", removed)
	}
	return nil
}
