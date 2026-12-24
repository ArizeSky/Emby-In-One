package backend

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
)

type upstreamDeletion struct {
	serverID    string
	operationID string
	requestKey  string // also recognizes a retry from a legacy numeric URL
}

func (a *App) pendingUpstreamDeletions() ([]upstreamDeletion, error) {
	if a.IDStore == nil {
		return nil, errors.New("deletion journal unavailable")
	}
	db := a.IDStore.DB()
	if db == nil {
		// A memory-only store has no durable state to finish later.
		return nil, nil
	}
	var pending []upstreamDeletion
	err := db.withReadLock(func() error {
		stmt, err := db.prepare("SELECT server_id, operation_id, request_key FROM pending_upstream_deletions ORDER BY server_id")
		if err != nil {
			return err
		}
		defer stmt.finalize()
		for {
			row, err := stmt.step()
			if err != nil || !row {
				return err
			}
			pending = append(pending, upstreamDeletion{stmt.columnText(0), stmt.columnText(1), stmt.columnText(2)})
		}
	})
	return pending, err
}

// The intent must reach disk before the separate atomic config-file replacement.
// Use FULL only for this infrequent autocommit under the connection write lock.
func (d upstreamDeletion) record(db *sqliteDB) error {
	if db == nil {
		return nil
	}
	return db.withWriteLock(func() (result error) {
		mode, err := db.queryTextLocked("PRAGMA synchronous")
		if err != nil {
			return err
		}
		switch mode {
		case "0", "1":
			if err := db.exec("PRAGMA synchronous=FULL"); err != nil {
				return err
			}
			defer func() { result = errors.Join(result, db.exec("PRAGMA synchronous="+mode)) }()
		case "2", "3":
		default:
			return errors.New("unknown SQLite synchronous mode")
		}
		return db.execParams("INSERT INTO pending_upstream_deletions(server_id,operation_id,request_key) VALUES (?,?,?)", d.serverID, d.operationID, d.requestKey)
	})
}

func (d upstreamDeletion) clear(db *sqliteDB) error {
	if db == nil {
		return nil
	}
	return db.writeParams("DELETE FROM pending_upstream_deletions WHERE server_id=? AND operation_id=?", d.serverID, d.operationID)
}

func (d upstreamDeletion) configured(cfg Config) bool {
	return slices.ContainsFunc(cfg.Upstream, func(u UpstreamConfig) bool { return u.ID == d.serverID })
}

// Runs before requests are served or under the admin mutation lock. Each step
// tolerates replay after an interruption between that step and journal removal.
func (a *App) finishUpstreamDeletion(d upstreamDeletion) error {
	if d.configured(a.ConfigStore.Snapshot()) {
		return errors.New("upstream still configured")
	}
	// Startup can degrade individual stores; keep the intent until every
	// durable cleanup owner is available, instead of silently omitting one.
	// A memory-only store has no durable owners (they all need the database).
	durable := a.IDStore.DB() != nil
	if durable && (a.UserStore == nil || a.HiddenLibraries == nil || a.LocalMediaLists == nil || a.UpstreamActivity == nil) {
		return errors.New("cleanup store unavailable")
	}
	a.invalidateUpstreamLibraryCache(d.serverID)
	if err := a.IDStore.removeServer(d.serverID, a.EpisodeInventory); err != nil {
		return errors.New("remove identities")
	}
	if err := a.reconcileLocalMediaListReferences(); err != nil {
		return errors.New("reconcile lists")
	}
	if a.UserStore != nil {
		if err := a.UserStore.RemoveServerGrants(d.serverID); err != nil {
			return errors.New("remove grants")
		}
	}
	if a.HiddenLibraries != nil {
		if err := a.HiddenLibraries.RemoveServer(d.serverID); err != nil {
			return errors.New("remove hidden libraries")
		}
	}
	if err := a.purgeUpstreamActivityServer(d.serverID); err != nil {
		return errors.New("remove activity")
	}
	if err := d.clear(a.IDStore.DB()); err != nil {
		return errors.New("clear deletion journal")
	}
	return nil
}

// retryUpstreamDeletions finishes interrupted deletions from the maintenance
// tick: the removed upstream is no longer listed in the admin UI, so an
// administrator cannot be expected to retry it by hand.
func (a *App) retryUpstreamDeletions() {
	a.adminMutationMu.Lock()
	defer a.adminMutationMu.Unlock()
	a.recoverUpstreamDeletions()
}

func (a *App) recoverUpstreamDeletions() {
	pending, err := a.pendingUpstreamDeletions()
	if err != nil {
		a.Logger.Warnf("upstream deletion journal unavailable during startup")
		return
	}
	cfg := a.ConfigStore.Snapshot()
	for _, d := range pending {
		if d.configured(cfg) {
			// The config write never happened, or this ID was reintroduced.
			// Both cases leave the configured instance and its data intact.
			if d.clear(a.IDStore.DB()) != nil {
				err = errors.New("cancel configured deletion")
			} else {
				err = nil
			}
		} else {
			err = a.finishUpstreamDeletion(d)
		}
		if err != nil {
			a.Logger.Warnf("upstream deletion recovery pending: operation=%s step=%s", d.operationID, err)
		}
	}
}

func (d upstreamDeletion) retryPath() string {
	if d.operationID == "" {
		return ""
	}
	return "/admin/api/upstream/" + url.PathEscape(d.serverID) + "?operationId=" + d.operationID
}

// stage is an internal diagnostic label; never pass upstream or SQL error text.
func (a *App) writeDeletionFailure(w http.ResponseWriter, d upstreamDeletion, stage string) {
	if a.Logger != nil && a.noticeThrottle.allow("upstream-deletion:"+stage) {
		a.Logger.Warnf("upstream deletion failed: operation=%s step=%s", d.operationID, stage)
	}
	body := map[string]any{"error": "上游删除未完成，请重试", "retryable": true}
	if d.operationID != "" {
		body["operationId"] = d.operationID
		body["retryPath"] = d.retryPath()
	}
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, body)
}

// Older journal rows may contain a noncanonical index. Stable IDs are opaque.
func canonicalDeletionIndex(key string) string {
	if index, err := strconv.Atoi(key); err == nil && index >= 0 {
		return strconv.Itoa(index)
	}
	return key
}

func (a *App) handleAdminUpstreamDelete(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	pending, err := a.pendingUpstreamDeletions()
	if err != nil {
		a.writeDeletionFailure(w, upstreamDeletion{}, "read deletion journal")
		return
	}
	key := r.PathValue("id")
	if key == "" {
		key = r.PathValue("index")
	}
	index, existing, ok := parsePathUpstream(r, &cfg)
	requestKey := key
	stable := ok && existing.ID == key
	if !stable {
		requestKey = canonicalDeletionIndex(key)
	}
	op := r.URL.Query().Get("operationId")
	// A retry always addresses the old operation. Never reinterpret a stale
	// operation ID or shifted array index as permission to delete a new node.
	for _, d := range pending {
		sameIndex := !stable && d.requestKey != d.serverID && canonicalDeletionIndex(d.requestKey) == requestKey
		if d.serverID != key && !sameIndex {
			continue
		}
		if op != "" && op != d.operationID {
			continue
		}
		if op == "" {
			// A legacy numeric path key can now address a different server. The
			// pending journal row still belongs to the old server, so do not
			// clear it or delete anything; point the caller at the old operation.
			if ok && existing.ID != d.serverID {
				body := map[string]any{"error": "该路径当前指向另一个服务器，旧删除操作仍需重试", "retryable": true}
				if d.operationID != "" {
					body["operationId"] = d.operationID
					body["retryPath"] = d.retryPath()
				}
				writeJSON(w, http.StatusConflict, body)
				return
			}
		}
		if d.configured(cfg) {
			if err := d.clear(a.IDStore.DB()); err != nil {
				a.writeDeletionFailure(w, d, "clear deletion journal")
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": "上游仍在配置中，旧删除操作已取消"})
			return
		}
		a.completeAdminDeletion(w, d)
		return
	}
	if op != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "删除操作已结束或不匹配"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Server not found"})
		return
	}
	d := upstreamDeletion{serverID: existing.ID, operationID: randomHex(16), requestKey: requestKey}
	if err := d.record(a.IDStore.DB()); err != nil {
		a.writeDeletionFailure(w, upstreamDeletion{}, "record deletion")
		return
	}
	cfg.Upstream = slices.Delete(cfg.Upstream, index, index+1)
	if err := a.commitConfigSettingsOnly(cfg); err != nil {
		// The live config still owns this ID. A failed journal cleanup is
		// safe on recovery because recovery checks the config first.
		if clearErr := d.clear(a.IDStore.DB()); clearErr != nil {
			a.writeDeletionFailure(w, d, "clear deletion journal")
			return
		}
		a.writeDeletionFailure(w, upstreamDeletion{}, "save config")
		return
	}
	a.completeAdminDeletion(w, d)
}

func (a *App) completeAdminDeletion(w http.ResponseWriter, d upstreamDeletion) {
	if err := a.finishUpstreamDeletion(d); err != nil {
		a.writeDeletionFailure(w, d, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}
