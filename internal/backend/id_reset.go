package backend

import (
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

type resetRecords struct {
	Watch             int `json:"watch"`
	Preferences       int `json:"preferences"`
	ListEntries       int `json:"listEntries"`
	ClientPreferences int `json:"clientPreferences"`
}

type resetWrite struct {
	query string
	args  []any
}
type resetPlan struct {
	db                            *sqliteDB
	tables                        map[string]bool
	records                       resetRecords
	mappings, migrated, unmatched int
	old                           map[string][]AdditionalInstance
	owners                        map[AdditionalInstance]string
	separated                     map[string]string
	writes                        []resetWrite
}

func (p *resetPlan) write(query string, args ...any) {
	p.writes = append(p.writes, resetWrite{query, args})
}

func (p *resetPlan) scan(table, query string, visit func(*sqliteStmt) error, args ...any) error {
	if !p.tables[table] {
		return nil
	}
	stmt, err := p.db.prepare(query)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	if err = stmt.bindAll(args...); err != nil {
		return err
	}
	for {
		ok, err := stmt.step()
		if err != nil || !ok {
			return err
		}
		if err = visit(stmt); err != nil {
			return err
		}
	}
}

// The caller holds the live read lock or the startup write transaction.
// Only referenced IDs enter the cache, including misses and session IDs.
func planIDReset(db *sqliteDB) (*resetPlan, error) {
	p := &resetPlan{
		db: db, tables: map[string]bool{}, old: map[string][]AdditionalInstance{},
		owners: map[AdditionalInstance]string{}, separated: map[string]string{},
	}
	rebuild := []string{
		"id_episode_separations", "id_additional_instances", "id_resource_parents", "image_sources",
		"episode_inventory_entries", "episode_inventory_heads", "id_mappings",
	}
	for _, table := range append(rebuild, "user_watch_progress", "user_item_preferences", "local_media_list_entries", "client_preferences") {
		exists, err := tableExists(db, table)
		if err != nil {
			return nil, err
		}
		p.tables[table] = exists
	}
	for _, table := range rebuild {
		if p.tables[table] {
			p.write("DELETE FROM " + table)
		}
	}
	if err := p.scan("id_mappings", "SELECT count(*) FROM id_mappings", func(s *sqliteStmt) error { p.mappings = s.columnInt(0); return nil }); err != nil {
		return nil, err
	}
	for _, step := range []func() error{p.separations, p.watch, p.preferences, p.lists, p.clients} {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *resetPlan) apply() error {
	prepared := map[string]*sqliteStmt{}
	defer func() {
		for _, stmt := range prepared {
			stmt.finalize()
		}
	}()
	for _, w := range p.writes {
		stmt := prepared[w.query]
		if stmt == nil {
			var err error
			stmt, err = p.db.prepare(w.query)
			if err != nil {
				return err
			}
			prepared[w.query] = stmt
		}
		if err := stmt.exec(w.args...); err != nil {
			return err
		}
	}
	return nil
}

func (p *resetPlan) copies(id string) ([]AdditionalInstance, error) {
	if rows, ok := p.old[id]; ok {
		return rows, nil
	}
	var rows []AdditionalInstance
	read := func(s *sqliteStmt) error {
		rows = append(rows, AdditionalInstance{OriginalID: s.columnText(0), ServerID: s.columnText(1)})
		return nil
	}
	err := p.scan("id_mappings", "SELECT original_id,server_id,kind FROM id_mappings WHERE virtual_id=?", func(s *sqliteStmt) error {
		if s.columnText(2) == idKindSession {
			rows = []AdditionalInstance{}
			return nil
		}
		return read(s)
	}, id)
	if err == nil && len(rows) > 0 {
		err = p.scan("id_additional_instances", "SELECT original_id,server_id FROM id_additional_instances WHERE virtual_id=?", read, id)
	}
	p.old[id] = rows
	return rows, err
}

func (p *resetPlan) create(c AdditionalInstance) string {
	if id := p.owners[c]; id != "" {
		return id
	}
	id := randomHex(16)
	p.owners[c] = id
	p.write(sqliteInsertIDMapping, id, c.OriginalID, c.ServerID, idKindResource, 0)
	return id
}

func (p *resetPlan) separations() error {
	return p.scan("id_episode_separations", "SELECT first_id,second_id FROM id_episode_separations", func(s *sqliteStmt) error {
		var pair episodeSeparation
		for i := range pair {
			old := s.columnText(i)
			if p.separated[old] == "" {
				rows, err := p.copies(old)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					continue
				}
				// Aliases of one side share their copies and become one entry.
				id := ""
				for _, c := range rows {
					if id = p.owners[c]; id != "" {
						break
					}
				}
				if id == "" {
					id = p.create(rows[0])
				}
				p.separated[old] = id
				for _, c := range rows {
					if p.owners[c] != "" {
						continue
					}
					p.owners[c] = id
					p.write(sqliteInsertAdditionalInstance, id, c.OriginalID, c.ServerID)
				}
			}
			pair[i] = p.separated[old]
		}
		if pair[0] != "" && pair[1] != "" && pair[0] != pair[1] {
			key := separationKey(pair[0], pair[1])
			p.write("INSERT OR IGNORE INTO id_episode_separations(first_id,second_id) VALUES(?,?)", key[0], key[1])
		}
		return nil
	})
}

type resetMatch struct{ changed, missing bool }

func (p *resetPlan) count(m resetMatch, n *int) {
	if m.changed || m.missing {
		*n++
	}
	if m.missing {
		p.unmatched++
	} else if m.changed {
		p.migrated++
	}
}

func (p *resetPlan) resolve(m *resetMatch, id string, source AdditionalInstance) (string, error) {
	if strings.HasPrefix(id, "eio_") || !p.tables["id_mappings"] {
		return id, nil
	}
	if next := p.separated[id]; next != "" {
		m.changed = true
		return next, nil
	}
	rows, err := p.copies(id)
	if err != nil {
		return "", err
	}
	if len(rows) > 0 && !slices.Contains(rows, source) {
		source = rows[0]
	}
	if source.ServerID == "" || source.OriginalID == "" || (rows != nil && len(rows) == 0) {
		m.missing = true
		return id, nil
	}
	m.changed = true
	return p.create(source), nil
}

// Retain the entire descriptive row, changing only its IDs and merged state.
// Ordering places the newest row with metadata first in each alias group.
func (p *resetPlan) watch() error {
	type group struct {
		row     int64
		series  string
		runtime int64
		aliases []string
		rows    map[string]WatchProgress
	}
	groups := map[[2]string]*group{}
	err := p.scan("user_watch_progress", `SELECT rowid,proxy_user_id,virtual_item_id,server_id,original_item_id,series_virtual_id,series_original_id,
 position_ticks,played,is_favorite,last_played,played_revision,runtime_ticks FROM user_watch_progress
 ORDER BY (item_type<>'') DESC,last_played DESC,rowid DESC`, func(s *sqliteStmt) error {
		var m resetMatch
		old, server := s.columnText(2), s.columnText(3)
		id, err := p.resolve(&m, old, AdditionalInstance{s.columnText(4), server})
		if err != nil {
			return err
		}
		series := s.columnText(5)
		if series != "" || s.columnText(6) != "" {
			// An unknown series does not make the watch row itself unmatched.
			var parent resetMatch
			series, err = p.resolve(&parent, series, AdditionalInstance{s.columnText(6), server})
			if err != nil {
				return err
			}
			m.changed = m.changed || parent.changed
		}
		p.count(m, &p.records.Watch)
		if !m.changed {
			return nil
		}
		key := [2]string{s.columnText(1), id}
		g := groups[key]
		if g == nil {
			g = &group{row: s.columnInt64(0), series: series, rows: map[string]WatchProgress{}}
			groups[key] = g
		} else {
			p.write("DELETE FROM user_watch_progress WHERE rowid=?", s.columnInt64(0))
		}
		// The kept row may be a bare favourite: take what it lacks from the others.
		if g.series == "" {
			g.series = series
		}
		if g.runtime == 0 {
			g.runtime = s.columnInt64(12)
		}
		g.aliases = append(g.aliases, old)
		g.rows[old] = WatchProgress{PositionTicks: s.columnInt64(7), Played: s.columnInt(8) != 0, IsFavorite: s.columnInt(9) != 0, LastPlayed: s.columnInt64(10), PlayedRevision: s.columnInt64(11), RuntimeTicks: s.columnInt64(12)}
		return nil
	})
	if err != nil {
		return err
	}
	for key, g := range groups {
		if len(g.aliases) == 1 {
			p.write("UPDATE user_watch_progress SET virtual_item_id=?,series_virtual_id=? WHERE rowid=?", key[1], g.series, g.row)
			continue
		}
		v := mergeWatchProgress(g.aliases, g.rows)
		if v.RuntimeTicks > 0 {
			g.runtime = v.RuntimeTicks // belongs to the position
		}
		p.write(`UPDATE user_watch_progress SET virtual_item_id=?,series_virtual_id=?,position_ticks=?,runtime_ticks=?,played=?,is_favorite=?,last_played=?,played_revision=? WHERE rowid=?`, key[1], g.series, v.PositionTicks, g.runtime, boolToInt(v.Played), boolToInt(v.IsFavorite), v.LastPlayed, v.PlayedRevision, g.row)
	}
	return nil
}

func (p *resetPlan) preferences() error {
	seen := map[[2]string]bool{}
	return p.scan("user_item_preferences", "SELECT rowid,proxy_user_id,virtual_item_id FROM user_item_preferences ORDER BY hide_revision DESC,rowid DESC", func(s *sqliteStmt) error {
		var m resetMatch
		id, err := p.resolve(&m, s.columnText(2), AdditionalInstance{})
		if err != nil {
			return err
		}
		p.count(m, &p.records.Preferences)
		if m.changed {
			key := [2]string{s.columnText(1), id}
			if seen[key] {
				p.write("DELETE FROM user_item_preferences WHERE rowid=?", s.columnInt64(0))
			} else {
				seen[key] = true
				p.write("UPDATE user_item_preferences SET virtual_item_id=? WHERE rowid=?", id, s.columnInt64(0))
			}
		}
		return nil
	})
}

// Every start already removes list entries whose ID does not resolve, so those
// are not reported as kept.
func (p *resetPlan) lists() error {
	return p.scan("local_media_list_entries", "SELECT rowid,item_virtual_id FROM local_media_list_entries", func(s *sqliteStmt) error {
		var m resetMatch
		id, err := p.resolve(&m, s.columnText(1), AdditionalInstance{})
		if err != nil {
			return err
		}
		m.missing = false
		p.count(m, &p.records.ListEntries)
		if m.changed {
			p.write("UPDATE local_media_list_entries SET item_virtual_id=? WHERE rowid=?", id, s.columnInt64(0))
		}
		return nil
	})
}

func (p *resetPlan) rewriteString(m *resetMatch, value string) (string, error) {
	parts := strings.Split(value, ",")
	for i, part := range parts {
		id := strings.TrimSpace(part)
		if len(id) != 32 {
			continue
		}
		if _, err := hex.DecodeString(id); err != nil {
			continue
		}
		next, err := p.resolve(m, id, AdditionalInstance{})
		if err != nil {
			return "", err
		}
		parts[i] = strings.Replace(part, id, next, 1)
	}
	return strings.Join(parts, ","), nil
}

func (p *resetPlan) rewriteJSON(m *resetMatch, value any) (any, error) {
	switch v := value.(type) {
	case string:
		return p.rewriteString(m, v)
	case []any:
		for i, item := range v {
			next, err := p.rewriteJSON(m, item)
			if err != nil {
				return nil, err
			}
			v[i] = next
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			key, err := p.rewriteString(m, k)
			if err != nil {
				return nil, err
			}
			next, err := p.rewriteJSON(m, item)
			if err != nil {
				return nil, err
			}
			out[key] = next
		}
		return out, nil
	}
	return value, nil
}

func (p *resetPlan) clients() error {
	seen := map[[4]string]bool{}
	return p.scan("client_preferences", "SELECT rowid,user_id,namespace,target_id,client,json FROM client_preferences ORDER BY updated_at DESC,rowid DESC", func(s *sqliteStmt) error {
		var m resetMatch
		target, err := p.rewriteString(&m, s.columnText(3))
		if err != nil {
			return err
		}
		raw := s.columnText(5)
		var value any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if err = decoder.Decode(&value); err == nil && json.Valid([]byte(raw)) {
			// Other 32-digit values in the payload are not item IDs.
			var body resetMatch
			if value, err = p.rewriteJSON(&body, value); err != nil {
				return err
			}
			if body.changed {
				data, err := json.Marshal(value)
				if err != nil {
					return err
				}
				raw, m.changed = string(data), true
			}
		}
		p.count(m, &p.records.ClientPreferences)
		if !m.changed {
			return nil
		}
		key := [4]string{s.columnText(1), s.columnText(2), target, s.columnText(4)}
		if seen[key] {
			p.write("DELETE FROM client_preferences WHERE rowid=?", s.columnInt64(0))
			return nil
		}
		seen[key] = true
		p.write("UPDATE client_preferences SET target_id=?,json=? WHERE rowid=?", target, raw, s.columnInt64(0))
		return nil
	})
}
