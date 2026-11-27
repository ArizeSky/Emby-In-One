package backend

// Client preference persistence (execution package A, §11).
//
// Emby clients store their per-account UI state through two API generations:
// DisplayPreferences (one object per display target and client name) and
// UserSettings (one dictionary per account). Both are answered locally by
// client_preferences_routes.go; this file is the only persistence layer and
// never talks to an upstream.
//
// Rows are keyed by (user_id, namespace, target_id, client): the stable local
// account ID, the API family, the display target (a global name such as
// "usersettings", or a visible library/container virtual ID) and the client's own
// name. The payload is the normalized DTO as JSON, with a per-row revision and
// an update timestamp for diagnostics. Writes go through the shared SQLite
// connection's read/write locks exactly like the other stores, and a patch
// reads, merges, validates and writes inside one transaction so two concurrent
// patches of the same key cannot lose one another.

import (
	"errors"
	"fmt"
	"time"
)

// Namespaces of the two client preference families. They are stored rather than
// inferred so a future family can share the table without changing the schema.
const (
	clientPreferenceNamespaceDisplay = "displaypreferences"
	clientPreferenceNamespaceUser    = "usersettings"
)

// errClientPreferencesUnavailable reports a store that could not be initialized
// (the shared database was unavailable). Handlers translate it to 503; it must
// never be turned into a successful-looking default for a write.
var errClientPreferencesUnavailable = errors.New("client preferences store unavailable")

// clientPreferenceRecord is one stored preference row.
type clientPreferenceRecord struct {
	UserID    string
	Namespace string
	TargetID  string
	Client    string
	JSON      []byte
	Revision  int64
	UpdatedAt int64
}

// clientPreferencesStore owns the client_preferences table on the shared
// SQLite connection. It never opens or closes the connection itself.
type clientPreferencesStore struct {
	db     *sqliteDB
	logger *Logger
}

// newClientPreferencesStore creates the table when it is missing (an existing
// deployment's database only gains the new table) and returns a store bound to
// the shared connection.
func newClientPreferencesStore(db *sqliteDB, logger *Logger) (*clientPreferencesStore, error) {
	if db == nil {
		return nil, fmt.Errorf("client preferences: SQLite database handle is nil")
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS client_preferences (
			user_id TEXT NOT NULL,
			namespace TEXT NOT NULL,
			target_id TEXT NOT NULL,
			client TEXT NOT NULL,
			json TEXT NOT NULL,
			revision INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, namespace, target_id, client)
		);
	`); err != nil {
		return nil, fmt.Errorf("client preferences: create table: %w", err)
	}
	if logger != nil {
		logger.Infof("ClientPreferencesStore initialized")
	}
	return &clientPreferencesStore{db: db, logger: logger}, nil
}

// Get returns the stored row, or nil when the key has never been written. A nil
// store reports unavailability so a read cannot be mistaken for "no record yet"
// (which would answer built-in defaults despite a broken database).
func (s *clientPreferencesStore) Get(userID, namespace, targetID, client string) (*clientPreferenceRecord, error) {
	if s == nil || s.db == nil {
		return nil, errClientPreferencesUnavailable
	}
	var record *clientPreferenceRecord
	err := s.db.withReadLock(func() error {
		loaded, err := s.getLocked(userID, namespace, targetID, client)
		record = loaded
		return err
	})
	if err != nil {
		return nil, err
	}
	return record, nil
}

// getLocked reads one row under an already-held connection lock. It exists so
// Get and the transactional writers share one SELECT.
func (s *clientPreferencesStore) getLocked(userID, namespace, targetID, client string) (*clientPreferenceRecord, error) {
	stmt, err := s.db.prepare(`SELECT json, revision, updated_at FROM client_preferences
		WHERE user_id = ? AND namespace = ? AND target_id = ? AND client = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(userID, namespace, targetID, client); err != nil {
		return nil, err
	}
	hasRow, err := stmt.step()
	if err != nil {
		return nil, err
	}
	if !hasRow {
		return nil, nil
	}
	return &clientPreferenceRecord{
		UserID:    userID,
		Namespace: namespace,
		TargetID:  targetID,
		Client:    client,
		JSON:      []byte(stmt.columnText(0)),
		Revision:  stmt.columnInt64(1),
		UpdatedAt: stmt.columnInt64(2),
	}, nil
}

// Replace stores payload as the complete value of the key. The revision is
// allocated inside the transaction from the row that is already there, so a
// concurrent replace of the same key cannot reuse a revision.
func (s *clientPreferencesStore) Replace(userID, namespace, targetID, client string, payload []byte) (*clientPreferenceRecord, error) {
	if s == nil || s.db == nil {
		return nil, errClientPreferencesUnavailable
	}
	record := &clientPreferenceRecord{
		UserID:    userID,
		Namespace: namespace,
		TargetID:  targetID,
		Client:    client,
		JSON:      append([]byte(nil), payload...),
	}
	err := s.db.withWriteTx(func() error {
		old, err := s.getLocked(userID, namespace, targetID, client)
		if err != nil {
			return err
		}
		record.Revision = 1
		if old != nil {
			record.Revision = old.Revision + 1
		}
		record.UpdatedAt = time.Now().UnixMilli()
		return s.writeLocked(record)
	})
	if err != nil {
		return nil, err
	}
	return record, nil
}

// Patch is the read-merge-write pair of a partial update. merge receives the
// stored bytes (nil when the key is new) and returns the complete new payload;
// running it inside the transaction means the merged result is based on the row
// that is actually overwritten, so two concurrent patches both survive.
func (s *clientPreferencesStore) Patch(userID, namespace, targetID, client string, merge func(old []byte, found bool) ([]byte, error)) (*clientPreferenceRecord, error) {
	if s == nil || s.db == nil {
		return nil, errClientPreferencesUnavailable
	}
	record := &clientPreferenceRecord{
		UserID:    userID,
		Namespace: namespace,
		TargetID:  targetID,
		Client:    client,
	}
	err := s.db.withWriteTx(func() error {
		old, err := s.getLocked(userID, namespace, targetID, client)
		if err != nil {
			return err
		}
		var oldJSON []byte
		found := old != nil
		record.Revision = 1
		if found {
			oldJSON = old.JSON
			record.Revision = old.Revision + 1
		}
		merged, err := merge(oldJSON, found)
		if err != nil {
			return err
		}
		record.JSON = append([]byte(nil), merged...)
		record.UpdatedAt = time.Now().UnixMilli()
		return s.writeLocked(record)
	})
	if err != nil {
		return nil, err
	}
	return record, nil
}

// writeLocked upserts one row under an already-held write transaction.
func (s *clientPreferencesStore) writeLocked(record *clientPreferenceRecord) error {
	return s.db.execParams(`INSERT INTO client_preferences
			(user_id, namespace, target_id, client, json, revision, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, namespace, target_id, client) DO UPDATE SET
			json = excluded.json,
			revision = excluded.revision,
			updated_at = excluded.updated_at`,
		record.UserID, record.Namespace, record.TargetID, record.Client,
		string(record.JSON), record.Revision, record.UpdatedAt)
}

// DeleteUser removes every preference row of one account. It is called from the
// administrator's account deletion so a recreated account with the same name
// cannot inherit the old one's client state (the IDs are random, but the table
// must not accumulate unreachable rows either).
func (s *clientPreferencesStore) DeleteUser(userID string) error {
	if s == nil || s.db == nil {
		return errClientPreferencesUnavailable
	}
	if userID == "" {
		return fmt.Errorf("client preferences: user id is required")
	}
	return s.db.withWriteTx(func() error {
		return s.db.execParams(`DELETE FROM client_preferences WHERE user_id = ?`, userID)
	})
}
