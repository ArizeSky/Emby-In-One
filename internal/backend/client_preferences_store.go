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
// connection's read/write locks exactly like the other stores.
//
// 锁顺序约定（sqlite_conn.go）：withWriteTx 持有共享连接的写锁，期间绝不能回调
// 别的存储。历史实现把 Partial 的合并/规范化放在 withWriteTx 内，而 UserSettings
// 的 HomeSections 校验会调用 IDStore.ResolveVirtualID / PhysicalInstances：IDStore
// 创建映射时先拿自己的 mutex、再写同一个 SQLite，于是形成
// 「SQLite 写锁 → IDStore.mu」与「IDStore.mu → SQLite 写锁」的反序等待。现在
// Patch 改为：锁外读旧行 → 锁外执行合并/规范化回调（可安全调用 IDStore）→ 锁内
// 按行 revision 比较更新；revision 变了就重新读、重新合并（有界重试），因此并发
// Partial 不会互相覆盖，也不会与目录新 ID 写入互相阻塞到死锁。

import (
	"bytes"
	"errors"
	"fmt"
	"time"
)

// Namespaces of the two client preference families. They are stored rather than
// inferred so a future family can share the table without changing the schema.
const (
	maxDisplayPreferencesPerUser     = 1000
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

// maxClientPreferencePatchAttempts bounds the optimistic-concurrency retries of
// one partial write. 同键并发只有极短窗口会撞 revision，有界重试既避免无限
// 循环，也保证极端争用下仍以明确的存储失败（503）收场而不是静默丢写。
const maxClientPreferencePatchAttempts = 16

// errClientPreferenceRevisionChanged 是 Patch 内部的乐观并发信号：合并所基于的
// 行在写回前被别人改过。它永远不会传给 handler，只触发一次重新读取与重跑合并。
var errClientPreferenceRevisionChanged = errors.New("client preferences: row revision changed")

// Patch is the read-merge-write pair of a partial update. merge receives the
// stored bytes (nil when the key is new) and returns the complete new payload.
//
// merge 在 SQLite 锁外执行，因为 UserSettings 的 HomeSections 规范化需要调用
// IDStore（解析库引用、裁剪不可见项），而 IDStore 会在自己的 mutex 内写同一个
// SQLite；在写事务里回调它会造成锁序反转（见文件头）。写回使用行 revision 做
// 比较交换：若期间行已变化，就重新读最新行并重跑 merge，因此同键并发 Partial
// 仍会合并而不是丢失其中一笔。
func (s *clientPreferencesStore) Patch(userID, namespace, targetID, client string, merge func(old []byte, found bool) ([]byte, error)) (*clientPreferenceRecord, error) {
	if s == nil || s.db == nil {
		return nil, errClientPreferencesUnavailable
	}
	for attempt := 0; attempt < maxClientPreferencePatchAttempts; attempt++ {
		// 1) 只在连接读锁内读旧行；这一步不做任何跨存储调用。
		old, err := s.Get(userID, namespace, targetID, client)
		if err != nil {
			return nil, err
		}
		found := old != nil
		var oldJSON []byte
		baseRevision := int64(0)
		if found {
			oldJSON = bytes.Clone(old.JSON)
			baseRevision = old.Revision
		}
		// 2) 锁外合并/规范化：回调可能需要 IDStore（另一把 mutex、会写同一个
		// SQLite），所以绝不能在 withWriteTx 内执行。
		merged, err := merge(oldJSON, found)
		if err != nil {
			return nil, err
		}
		record := &clientPreferenceRecord{
			UserID:    userID,
			Namespace: namespace,
			TargetID:  targetID,
			Client:    client,
			JSON:      append([]byte(nil), merged...),
			Revision:  baseRevision + 1,
			UpdatedAt: time.Now().UnixMilli(),
		}
		// 3) 锁内按 revision 比较更新：行还是合并所基于的那一版才写入。
		err = s.db.withWriteTx(func() error {
			current, err := s.getLocked(userID, namespace, targetID, client)
			if err != nil {
				return err
			}
			currentFound := current != nil
			if currentFound != found {
				return errClientPreferenceRevisionChanged
			}
			// Eviction and recreation can reuse the same revision.
			if currentFound && (current.Revision != baseRevision || !bytes.Equal(current.JSON, old.JSON)) {
				return errClientPreferenceRevisionChanged
			}
			return s.writeLocked(record)
		})
		if err == nil {
			return record, nil
		}
		if !errors.Is(err, errClientPreferenceRevisionChanged) {
			return nil, err
		}
		// 4) 有界重试：重新读取最新行，基于它重跑合并，另一笔并发写入才会保留。
	}
	return nil, fmt.Errorf("client preferences: patch revision conflict persisted after %d attempts", maxClientPreferencePatchAttempts)
}

// writeLocked upserts one row under an already-held write transaction.
func (s *clientPreferencesStore) writeLocked(record *clientPreferenceRecord) error {
	if record.Namespace == clientPreferenceNamespaceDisplay && record.Revision == 1 {
		// Reserve one slot for this new key. rowid breaks ties within a millisecond.
		if err := s.db.execParams(`DELETE FROM client_preferences WHERE rowid IN (
 SELECT rowid FROM client_preferences WHERE user_id=? AND namespace=?
 ORDER BY updated_at DESC,rowid DESC LIMIT -1 OFFSET ?)`, record.UserID, record.Namespace, maxDisplayPreferencesPerUser-1); err != nil {
			return err
		}
	}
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
