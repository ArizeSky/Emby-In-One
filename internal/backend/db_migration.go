package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func tableExists(db *sqliteDB, tableName string) (bool, error) {
	stmt, err := db.prepare("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?")
	if err != nil {
		return false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(tableName); err != nil {
		return false, err
	}
	hasRow, err := stmt.step()
	return hasRow, err
}

func tableHasColumn(db *sqliteDB, tableName, columnName string) (bool, error) {
	if !safeSQLIdentifier(tableName) || !safeSQLIdentifier(columnName) {
		return false, fmt.Errorf("unsafe SQL identifier %q.%q", tableName, columnName)
	}
	exists, err := tableExists(db, tableName)
	if err != nil || !exists {
		return false, err
	}
	stmt, err := db.prepare(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer stmt.finalize()
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return false, err
		}
		if !hasRow {
			break
		}
		name := stmt.columnText(1)
		if strings.EqualFold(name, columnName) {
			return true, nil
		}
	}
	return false, nil
}

// legacyMigrationTables are the tables that used the positional server_index.
var legacyMigrationTables = []string{"id_mappings", "id_additional_instances", "user_servers", "user_watch_progress"}

// Evidence file for the legacy server_index -> server_id migration.
//
// The old schema identified an upstream only by its position in the configured
// list and never persisted that position's identity, so the current list order is
// NOT proof of the historic order: an equal-length reorder would silently bind
// grants, watch progress and mappings to a different server. A rewrite is allowed
// only when the index -> server identity is provable: (1) nothing order-dependent
// exists (all legacy tables empty), (2) every stored index is pinned by durable
// server_id evidence already in the database, or (3) an operator-confirmed
// verification file supplies the complete historic mapping. Otherwise the
// migration refuses and keeps the untouched legacy schema, writing an unconfirmed
// template for the operator. The file lives next to the database in the data
// directory: <dataDir>/mappings.db.legacy-server-id-mapping.json
// (legacyMigrationEvidencePath), is owner-only and is never written as confirmed.
const legacyMappingEvidenceSchema = 1

const legacyMappingEvidenceNote = "UNCONFIRMED TEMPLATE: this file is informational only and is rejected by the migration. " +
	"Verify every legacyIndexToServerId entry against the server list that was in effect when this database was written, " +
	"correct any reordered id, then set \"confirmed\" to true and restart. The migration only runs after that explicit confirmation."

// legacyMigrationEvidence is the JSON document an operator edits to confirm the
// historic index -> upstream-id mapping, and to audit what was used later.
type legacyMigrationEvidence struct {
	Schema                int               `json:"schema"`
	Confirmed             bool              `json:"confirmed"`
	Note                  string            `json:"note,omitempty"`
	GeneratedAt           string            `json:"generatedAt,omitempty"`
	LegacyIndexToServerID map[string]string `json:"legacyIndexToServerId"`
}

// legacyMigrationEvidencePath is the explicit-verification file for one database
// file, kept beside it in the same (already private) data directory.
func legacyMigrationEvidencePath(dbPath string) string {
	return dbPath + ".legacy-server-id-mapping.json"
}

// legacyTableUsage is the order-relevant inventory of one legacy table.
type legacyTableUsage struct {
	name     string
	rows     int64
	nullRows int64
	perIndex map[int]int64
	// serverIDByIndex records durable server_id evidence for a partially migrated
	// table that already carries both the positional and the id column.
	serverIDByIndex map[int]string
}

// legacyInventory is a read-only snapshot of everything the migration is about to
// depend on: every schema table's row count (used to verify the pre-migration
// snapshot), the per-index usage of every legacy table, and any persisted
// server_id evidence. It is collected before the rewrite and again inside the
// replacement transaction; a difference aborts the migration.
type legacyInventory struct {
	tables      []legacyTableUsage
	usedIndexes []int
	totalRows   int64
	tableCounts map[string]int64
}

func (inv legacyInventory) table(name string) (legacyTableUsage, bool) {
	for _, usage := range inv.tables {
		if usage.name == name {
			return usage, true
		}
	}
	return legacyTableUsage{}, false
}

// equal reports whether two inventories describe the same order-dependent state.
func (inv legacyInventory) equal(other legacyInventory) bool {
	if inv.totalRows != other.totalRows || len(inv.tables) != len(other.tables) || len(inv.usedIndexes) != len(other.usedIndexes) {
		return false
	}
	for i := range inv.usedIndexes {
		if inv.usedIndexes[i] != other.usedIndexes[i] {
			return false
		}
	}
	for i := range inv.tables {
		a, b := inv.tables[i], other.tables[i]
		if a.name != b.name || a.rows != b.rows || a.nullRows != b.nullRows ||
			len(a.perIndex) != len(b.perIndex) || len(a.serverIDByIndex) != len(b.serverIDByIndex) {
			return false
		}
		for index, rows := range a.perIndex {
			if b.perIndex[index] != rows {
				return false
			}
		}
		for index, id := range a.serverIDByIndex {
			if b.serverIDByIndex[index] != id {
				return false
			}
		}
	}
	if len(inv.tableCounts) != len(other.tableCounts) {
		return false
	}
	for table, count := range inv.tableCounts {
		if other.tableCounts[table] != count {
			return false
		}
	}
	return true
}

// legacyIndexProof is the proven identity mapping that the rewrite is allowed to
// use. Only indexes actually referenced by legacy rows appear in mapping.
type legacyIndexProof struct {
	mapping map[int]string
	source  string
	// anchors is how many stored indexes were pinned by durable server_id evidence
	// (zero on the confirmed-file path, used only for diagnostics).
	anchors int
}

func (p *legacyIndexProof) equal(other *legacyIndexProof) bool {
	if p == nil || other == nil || p.source != other.source || len(p.mapping) != len(other.mapping) {
		return false
	}
	for index, id := range p.mapping {
		if other.mapping[index] != id {
			return false
		}
	}
	return true
}

const (
	legacyProofSourceNoRows        = "no legacy rows to map"
	legacyProofSourcePersisted     = "persisted server_id evidence"
	legacyProofSourceConfirmedFile = "operator-confirmed mapping file"
)

// legacyMigrationRefusal is a policy refusal: the stored index -> server identity
// could not be proven, so the destructive rewrite did not start and the legacy
// schema (and every row) is still exactly as it was. Pre-migration backups are not
// written on this path because nothing is rewritten.
type legacyMigrationRefusal struct {
	detail         string
	evidencePath   string
	evidenceExists bool
	// template carries the positional candidate order the operator should review.
	// It is nil when the refusal itself already shows the current order cannot be
	// the historic one (uncovered/duplicate indexes, missing upstreams).
	template map[int]string
	// usedIndexes/configured are pre-formatted descriptions for the error text.
	usedIndexes string
	configured  string
	anchors     int
}

func (r *legacyMigrationRefusal) Error() string {
	var b strings.Builder
	b.WriteString("refusing to migrate the legacy server_index schema: ")
	b.WriteString(r.detail)
	if r.usedIndexes != "" {
		b.WriteString("; stored positional indexes: ")
		b.WriteString(r.usedIndexes)
	}
	if r.configured != "" {
		b.WriteString("; configured upstream order: ")
		b.WriteString(r.configured)
	}
	if r.anchors > 0 {
		b.WriteString(fmt.Sprintf("; durable server_id evidence covered %d stored index(es)", r.anchors))
	}
	b.WriteString("; the historic index->server identity cannot be proven, so the legacy schema, every row and every grant were kept unchanged")
	if r.evidencePath != "" {
		b.WriteString("; explicit verification file: ")
		b.WriteString(r.evidencePath)
	}
	return b.String()
}

func legacyIndexUsageDescription(inv legacyInventory) string {
	parts := make([]string, 0, len(inv.usedIndexes))
	for _, index := range inv.usedIndexes {
		var rows int64
		for _, usage := range inv.tables {
			rows += usage.perIndex[index]
		}
		parts = append(parts, fmt.Sprintf("%d(%d row(s))", index, rows))
	}
	return strings.Join(parts, ", ")
}

// legacyMappingDescription renders the proven mapping for the migration log, so
// the audit trail names which historic position became which upstream id.
func legacyMappingDescription(mapping map[int]string) string {
	indexes := make([]int, 0, len(mapping))
	for index := range mapping {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	parts := make([]string, 0, len(indexes))
	for _, index := range indexes {
		parts = append(parts, fmt.Sprintf("%d->%s", index, mapping[index]))
	}
	return strings.Join(parts, ", ")
}

func legacyUpstreamOrderDescription(upstreamIDs []string) string {
	const maxEntries = 8
	parts := make([]string, 0, len(upstreamIDs))
	for i, id := range upstreamIDs {
		if i == maxEntries {
			parts = append(parts, fmt.Sprintf("... %d more", len(upstreamIDs)-maxEntries))
			break
		}
		parts = append(parts, fmt.Sprintf("[%d]=%s", i, id))
	}
	return strings.Join(parts, ", ")
}

func buildLegacyMigrationRefusal(inv legacyInventory, upstreamIDs []string, evidencePath, detail string, wantTemplate, evidenceExists bool, anchors int) *legacyMigrationRefusal {
	refusal := &legacyMigrationRefusal{
		detail:         detail,
		evidencePath:   evidencePath,
		evidenceExists: evidenceExists,
		usedIndexes:    legacyIndexUsageDescription(inv),
		configured:     legacyUpstreamOrderDescription(upstreamIDs),
		anchors:        anchors,
	}
	if wantTemplate {
		refusal.template = map[int]string{}
		for _, index := range inv.usedIndexes {
			if index >= 0 && index < len(upstreamIDs) {
				refusal.template[index] = upstreamIDs[index]
			}
		}
	}
	return refusal
}

// migrateDatabaseToServerID inspects the database for legacy server_index columns
// and performs an atomic migration to server_id, but only when the historic
// index -> upstream identity is provable (see legacyMigrationEvidence above).
//
// Validation order matters: the complete inventory, the identity proof, and the
// pre-migration snapshot all happen before the replacement transaction starts, and
// the same inventory/proof are re-derived inside that transaction before the first
// DROP. A failure on any step leaves the legacy schema and its rows untouched.
func migrateDatabaseToServerID(db *sqliteDB, dbPath string, upstreamIDs []string, logger *Logger) error {
	if db == nil {
		return nil
	}
	needsMigration, err := legacyServerIndexMigrationNeeded(db)
	if err != nil {
		return err
	}
	if !needsMigration {
		return nil
	}

	inventory, err := analyzeLegacyServerIndexData(db)
	if err != nil {
		return err
	}
	proof, refusal, err := resolveLegacyIndexProof(db, dbPath, inventory, upstreamIDs, logger)
	if err != nil {
		return err
	}
	if refusal != nil {
		return refuseLegacyMigration(dbPath, refusal)
	}

	backupPath, err := backupLegacyDatabase(db, dbPath, inventory.tableCounts, logger)
	if err != nil {
		return err
	}

	if logger != nil {
		logger.Infof("Migrating SQLite schema from server_index to server_id (proof: %s; mapping: %s; pre-migration snapshot: %s)", proof.source, legacyMappingDescription(proof.mapping), backupPath)
	}

	return db.withWriteTx(func() error {
		recheck, err := collectLegacyServerIndexData(db)
		if err != nil {
			return err
		}
		if !inventory.equal(recheck) {
			return fmt.Errorf("legacy migration aborted before any schema change: the database changed while it was being validated; the legacy schema was kept (pre-migration snapshot: %s)", backupPath)
		}
		reproof, rerefusal, err := proveLegacyIndexMapping(db, dbPath, recheck, upstreamIDs, logger)
		if err != nil {
			return err
		}
		if rerefusal != nil {
			return fmt.Errorf("legacy migration aborted before any schema change: %v; the legacy schema was kept (pre-migration snapshot: %s)", rerefusal, backupPath)
		}
		if !proof.equal(reproof) {
			return fmt.Errorf("legacy migration aborted before any schema change: the proven identity mapping changed between validation and rewrite; the legacy schema was kept (pre-migration snapshot: %s)", backupPath)
		}
		if err := rewriteLegacyServerIndexTables(db, recheck, proof, logger); err != nil {
			return fmt.Errorf("migrate legacy server_index schema: %w", err)
		}
		if logger != nil {
			logger.Infof("SQLite database schema successfully migrated to server_id; pre-migration snapshot kept at %s", backupPath)
		}
		return nil
	})
}

// refuseLegacyMigration writes the (unconfirmed) verification template when the
// refusal is retryable, and returns the actionable error. A failure to write the
// template is itself a migration failure: the operator cannot fix the state
// without it, and the migration must never continue in that case.
func refuseLegacyMigration(dbPath string, refusal *legacyMigrationRefusal) error {
	message := refusal.Error()
	if len(refusal.template) == 0 {
		return errors.New(message)
	}
	if refusal.evidenceExists {
		return errors.New(message + "; the existing verification file was left untouched")
	}
	if strings.TrimSpace(refusal.evidencePath) == "" {
		return errors.New(message + "; no verification file can be written because the database has no file path")
	}
	written, err := legacyMappingTemplateWriter(refusal.evidencePath, refusal.template)
	if err != nil {
		return fmt.Errorf("%s; additionally the required verification template could not be written: %w", message, err)
	}
	return errors.New(message + "; an unconfirmed template was written to " + written +
		": compare every entry with the server list used when the database was written, then set \"confirmed\": true and restart")
}

// legacyMappingTemplateWriter is a test seam: production always writes the
// template through writeLegacyMappingTemplate. Tests replace it to prove that a
// failed template write aborts the migration instead of continuing without the
// operator's only recovery path.
var legacyMappingTemplateWriter = writeLegacyMappingTemplate

// writeLegacyMappingTemplate persists the unconfirmed template. It never writes a
// confirmed file: confirmation is an explicit operator act.
func writeLegacyMappingTemplate(path string, template map[int]string) (string, error) {
	payload := legacyMigrationEvidence{
		Schema:                legacyMappingEvidenceSchema,
		Confirmed:             false,
		Note:                  legacyMappingEvidenceNote,
		GeneratedAt:           time.Now().UTC().Format(time.RFC3339),
		LegacyIndexToServerID: map[string]string{},
	}
	for index, serverID := range template {
		payload.LegacyIndexToServerID[strconv.Itoa(index)] = serverID
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return path, err
	}
	encoded = append(encoded, '\n')
	if err := WriteFileAtomic(path, encoded, PrivateFileMode()); err != nil {
		return path, err
	}
	return path, nil
}

// legacyServerIndexMigrationNeeded reports whether any table still carries the
// positional column. It enumerates the schema instead of a fixed list so a table
// this package does not know about cannot be migrated implicitly.
func legacyServerIndexMigrationNeeded(db *sqliteDB) (bool, error) {
	needed := false
	err := db.withReadLock(func() error {
		tables, err := listSchemaTables(db)
		if err != nil {
			return err
		}
		for _, table := range tables {
			hasIndex, err := tableHasColumn(db, table, "server_index")
			if err != nil {
				return err
			}
			if hasIndex {
				needed = true
				return nil
			}
		}
		return nil
	})
	return needed, err
}

// analyzeLegacyServerIndexData collects the inventory under the connection read
// lock so no concurrent transaction can change what the proof is based on.
func analyzeLegacyServerIndexData(db *sqliteDB) (legacyInventory, error) {
	var inventory legacyInventory
	err := db.withReadLock(func() error {
		var inner error
		inventory, inner = collectLegacyServerIndexData(db)
		return inner
	})
	return inventory, err
}

// resolveLegacyIndexProof runs the proof under the connection read lock. The proof
// itself only reads the database and the verification file.
func resolveLegacyIndexProof(db *sqliteDB, dbPath string, inventory legacyInventory, upstreamIDs []string, logger *Logger) (*legacyIndexProof, *legacyMigrationRefusal, error) {
	var proof *legacyIndexProof
	var refusal *legacyMigrationRefusal
	err := db.withReadLock(func() error {
		var inner error
		proof, refusal, inner = proveLegacyIndexMapping(db, dbPath, inventory, upstreamIDs, logger)
		return inner
	})
	return proof, refusal, err
}

// listSchemaTables returns the user tables of the main schema. Callers hold the
// connection lock.
func listSchemaTables(db *sqliteDB) ([]string, error) {
	stmt, err := db.prepare("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	var tables []string
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			return tables, nil
		}
		name := stmt.columnText(0)
		if !safeSQLIdentifier(name) {
			return nil, fmt.Errorf("legacy schema check: table name %q is outside the internal identifier shape", name)
		}
		tables = append(tables, name)
	}
}

// tableRowCountLocked counts rows of one table. Callers hold the connection lock.
func tableRowCountLocked(db *sqliteDB, table string) (int64, error) {
	if !safeSQLIdentifier(table) {
		return 0, fmt.Errorf("unsafe table name %q", table)
	}
	stmt, err := db.prepare("SELECT COUNT(*) FROM " + table)
	if err != nil {
		return 0, err
	}
	defer stmt.finalize()
	hasRow, err := stmt.step()
	if err != nil {
		return 0, err
	}
	if !hasRow {
		return 0, fmt.Errorf("count %s: query returned no row", table)
	}
	return stmt.columnInt64(0), nil
}

// collectLegacyServerIndexData builds the complete migration inventory. Callers
// hold the connection lock. It refuses to describe a state it cannot fully
// account for instead of skipping it.
func collectLegacyServerIndexData(db *sqliteDB) (legacyInventory, error) {
	inventory := legacyInventory{tableCounts: map[string]int64{}}
	tables, err := listSchemaTables(db)
	if err != nil {
		return inventory, err
	}
	for _, table := range tables {
		count, err := tableRowCountLocked(db, table)
		if err != nil {
			return inventory, fmt.Errorf("legacy schema check: count %s: %w", table, err)
		}
		inventory.tableCounts[table] = count
	}
	for _, table := range tables {
		hasIndex, err := tableHasColumn(db, table, "server_index")
		if err != nil {
			return inventory, err
		}
		if !hasIndex {
			continue
		}
		if !isLegacyMigrationTable(table) {
			return inventory, fmt.Errorf("legacy schema check: table %s has a server_index column but no migration rule; refusing to guess how to map it", table)
		}
		usage, err := collectLegacyTableUsage(db, table)
		if err != nil {
			return inventory, err
		}
		inventory.tables = append(inventory.tables, usage)
		inventory.totalRows += usage.rows + usage.nullRows
	}
	// usedIndexes is the union across tables: one index can appear in every legacy
	// table, and the mapping only needs one entry per distinct position.
	usedSet := map[int]bool{}
	for _, usage := range inventory.tables {
		for index := range usage.perIndex {
			usedSet[index] = true
		}
	}
	for index := range usedSet {
		inventory.usedIndexes = append(inventory.usedIndexes, index)
	}
	sort.Ints(inventory.usedIndexes)
	return inventory, nil
}

func isLegacyMigrationTable(table string) bool {
	for _, legacy := range legacyMigrationTables {
		if legacy == table {
			return true
		}
	}
	return false
}

// collectLegacyTableUsage reads one legacy table's per-index rows, NULL indexes,
// and any already persisted server_id evidence. Callers hold the connection lock.
func collectLegacyTableUsage(db *sqliteDB, table string) (legacyTableUsage, error) {
	usage := legacyTableUsage{name: table, perIndex: map[int]int64{}, serverIDByIndex: map[int]string{}}
	stmt, err := db.prepare("SELECT server_index, COUNT(*) FROM " + table + " GROUP BY server_index")
	if err != nil {
		return usage, fmt.Errorf("legacy schema check: read %s.server_index: %w", table, err)
	}
	perIndexErr := func() error {
		defer stmt.finalize()
		for {
			hasRow, err := stmt.step()
			if err != nil {
				return err
			}
			if !hasRow {
				return nil
			}
			raw := stmt.columnText(0)
			count := stmt.columnInt64(1)
			if raw == "" {
				// A NULL index cannot be mapped to any upstream identity.
				usage.nullRows += count
				continue
			}
			index, convErr := strconv.Atoi(raw)
			if convErr != nil {
				return fmt.Errorf("legacy schema check: %s.server_index holds non-integer value %q", table, raw)
			}
			usage.perIndex[index] = count
			usage.rows += count
		}
	}()
	if perIndexErr != nil {
		return usage, fmt.Errorf("legacy schema check: read %s.server_index: %w", table, perIndexErr)
	}

	hasServerID, err := tableHasColumn(db, table, "server_id")
	if err != nil {
		return usage, err
	}
	if !hasServerID {
		return usage, nil
	}
	// A partially migrated table pins the historic identity directly: both the
	// positional index and the server id are present. Conflicting rows are not
	// evidence, they are a reason to refuse.
	evidenceStmt, err := db.prepare("SELECT server_index, server_id FROM " + table + " WHERE server_index IS NOT NULL")
	if err != nil {
		return usage, fmt.Errorf("legacy schema check: read persisted server_id evidence from %s: %w", table, err)
	}
	evidenceErr := func() error {
		defer evidenceStmt.finalize()
		for {
			hasRow, err := evidenceStmt.step()
			if err != nil {
				return err
			}
			if !hasRow {
				return nil
			}
			raw := evidenceStmt.columnText(0)
			serverID := evidenceStmt.columnText(1)
			index, convErr := strconv.Atoi(raw)
			if convErr != nil {
				return fmt.Errorf("legacy schema check: %s.server_index holds non-integer value %q", table, raw)
			}
			if serverID == "" {
				return fmt.Errorf("legacy identity evidence in %s is incomplete: index %d has an empty server_id", table, index)
			}
			if previous, ok := usage.serverIDByIndex[index]; ok && previous != serverID {
				return fmt.Errorf("legacy identity evidence in %s contradicts itself for index %d: %q vs %q", table, index, previous, serverID)
			}
			usage.serverIDByIndex[index] = serverID
		}
	}()
	if evidenceErr != nil {
		return usage, fmt.Errorf("legacy schema check: read persisted server_id evidence from %s: %w", table, evidenceErr)
	}
	return usage, nil
}

// proveLegacyIndexMapping derives the identity mapping the rewrite may use. The
// caller holds the connection lock. A nil proof+nil refusal cannot happen; a
// non-nil refusal means the caller must keep the legacy schema.
func proveLegacyIndexMapping(db *sqliteDB, dbPath string, inventory legacyInventory, upstreamIDs []string, logger *Logger) (*legacyIndexProof, *legacyMigrationRefusal, error) {
	evidencePath := legacyMigrationEvidencePath(dbPath)
	configured := make(map[string]bool, len(upstreamIDs))
	for i, id := range upstreamIDs {
		if strings.TrimSpace(id) == "" {
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("configured upstream #%d has an empty id", i), false, false, 0), nil
		}
		if configured[id] {
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("configured upstream id %q appears more than once", id), false, false, 0), nil
		}
		configured[id] = true
	}

	if inventory.totalRows == 0 {
		return &legacyIndexProof{mapping: map[int]string{}, source: legacyProofSourceNoRows}, nil, nil
	}
	if len(upstreamIDs) == 0 {
		return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
			"the database holds legacy server_index rows but no upstream is configured", false, false, 0), nil
	}
	for _, usage := range inventory.tables {
		if usage.nullRows > 0 {
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("%s holds %d row(s) with a NULL server_index", usage.name, usage.nullRows), false, false, 0), nil
		}
	}
	for _, index := range inventory.usedIndexes {
		if index < 0 || index >= len(upstreamIDs) {
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("stored server_index %d is outside the %d configured upstream(s)", index, len(upstreamIDs)), false, false, 0), nil
		}
	}

	// Durable evidence already persisted in the database is the strongest proof:
	// it does not depend on the current list order at all.
	anchors, err := collectPersistedLegacyIdentityAnchors(db, inventory)
	if err != nil {
		return nil, nil, err
	}
	proven := map[int]string{}
	var unproven []int
	for _, index := range inventory.usedIndexes {
		candidates := anchors[index]
		switch len(candidates) {
		case 0:
			unproven = append(unproven, index)
		case 1:
			for serverID := range candidates {
				if !configured[serverID] {
					return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
						fmt.Sprintf("persisted server_id evidence pins stored index %d to %q, which is not a configured upstream", index, serverID), false, false, len(anchors)), nil
				}
				proven[index] = serverID
			}
		default:
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("persisted server_id evidence pins stored index %d to more than one server (%s)", index, sortedAnchorDescription(candidates)), false, false, len(anchors)), nil
		}
	}
	if conflict := firstProvenIdentityConflict(proven); conflict != "" {
		return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath, conflict, false, false, len(anchors)), nil
	}
	if len(unproven) == 0 {
		if logger != nil {
			logger.Infof("legacy migration: every stored index is pinned by persisted server_id evidence (%s)", legacyIndexUsageDescription(inventory))
		}
		return &legacyIndexProof{mapping: proven, source: legacyProofSourcePersisted, anchors: len(proven)}, nil, nil
	}

	// Fall back to the explicit verification file. The current list order alone is
	// not proof: an equal-length reorder would pass a naive coverage check.
	raw, readErr := os.ReadFile(evidencePath)
	if readErr != nil {
		if !errors.Is(readErr, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("read the legacy mapping verification file %s: %w", evidencePath, readErr)
		}
		return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
			fmt.Sprintf("persisted server_id evidence covers only %d of %d stored index(es) (%s) and no explicit verification file exists",
				len(inventory.usedIndexes)-len(unproven), len(inventory.usedIndexes), legacyIndexUsageDescription(inventory)),
			true, false, len(anchors)), nil
	}
	var evidence legacyMigrationEvidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
			fmt.Sprintf("the verification file does not contain a valid JSON document: %v", err), false, true, len(anchors)), nil
	}
	mapping, validationErr := validateLegacyMappingEvidence(&evidence, inventory, upstreamIDs)
	if validationErr != nil {
		return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
			"the verification file is not usable: "+validationErr.Error(), false, true, len(anchors)), nil
	}
	for index, serverID := range proven {
		if mapped := mapping[index]; mapped != serverID {
			return nil, buildLegacyMigrationRefusal(inventory, upstreamIDs, evidencePath,
				fmt.Sprintf("the verification file maps stored index %d to %q, contradicting persisted server_id evidence %q", index, mapped, serverID), false, true, len(anchors)), nil
		}
	}
	if logger != nil {
		logger.Infof("legacy migration: using the operator-confirmed mapping file %s", evidencePath)
	}
	return &legacyIndexProof{mapping: mapping, source: legacyProofSourceConfirmedFile, anchors: len(proven)}, nil, nil
}

func sortedAnchorDescription(candidates map[string]bool) string {
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

// firstProvenIdentityConflict returns a description when two different indexes are
// pinned to the same upstream id (impossible for real distinct servers).
func firstProvenIdentityConflict(proven map[int]string) string {
	byID := map[string]int{}
	indexes := make([]int, 0, len(proven))
	for index := range proven {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		serverID := proven[index]
		if previous, ok := byID[serverID]; ok {
			return fmt.Sprintf("persisted server_id evidence maps stored indexes %d and %d to the same server %q", previous, index, serverID)
		}
		byID[serverID] = index
	}
	return ""
}

// collectPersistedLegacyIdentityAnchors gathers durable index -> server_id pins
// that already exist in the database:
//
//   - legacy tables that carry both server_index and server_id (partially migrated
//     schema), and
//   - image_sources rows joined to a legacy mapping on (virtual_id, original_id).
//
// A join through virtual_id+original_id is unambiguous: both values name the same
// physical item on that server. Callers hold the connection lock.
func collectPersistedLegacyIdentityAnchors(db *sqliteDB, inventory legacyInventory) (map[int]map[string]bool, error) {
	anchors := map[int]map[string]bool{}
	addAnchor := func(index int, serverID string) {
		if serverID == "" {
			return
		}
		if anchors[index] == nil {
			anchors[index] = map[string]bool{}
		}
		anchors[index][serverID] = true
	}
	for _, usage := range inventory.tables {
		for index, serverID := range usage.serverIDByIndex {
			addAnchor(index, serverID)
		}
	}

	hasImageSources, err := tableExists(db, "image_sources")
	if err != nil {
		return nil, err
	}
	if !hasImageSources {
		return anchors, nil
	}
	columns := []string{"server_id", "virtual_id", "original_id"}
	for _, column := range columns {
		hasColumn, err := tableHasColumn(db, "image_sources", column)
		if err != nil {
			return nil, err
		}
		if !hasColumn {
			return anchors, nil
		}
	}
	joins := []struct {
		table string
		alias string
	}{
		{"id_mappings", "m"},
		{"id_additional_instances", "a"},
	}
	for _, join := range joins {
		// Only tables present in the legacy inventory carry server_index; skip the
		// rest (they are either already migrated or absent).
		exists, err := tableHasColumn(db, join.table, "server_index")
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		query := fmt.Sprintf(
			"SELECT %[1]s.server_index, s.server_id FROM %[2]s %[1]s JOIN image_sources s ON s.virtual_id = %[1]s.virtual_id AND s.original_id = %[1]s.original_id WHERE %[1]s.server_index IS NOT NULL",
			join.alias, join.table)
		stmt, err := db.prepare(query)
		if err != nil {
			return nil, fmt.Errorf("legacy identity evidence: join image_sources with %s: %w", join.table, err)
		}
		collectErr := func() error {
			defer stmt.finalize()
			for {
				hasRow, err := stmt.step()
				if err != nil {
					return err
				}
				if !hasRow {
					return nil
				}
				index, convErr := strconv.Atoi(stmt.columnText(0))
				if convErr != nil {
					return fmt.Errorf("legacy identity evidence: %s.server_index holds non-integer value %q", join.table, stmt.columnText(0))
				}
				addAnchor(index, stmt.columnText(1))
			}
		}()
		if collectErr != nil {
			return nil, fmt.Errorf("legacy identity evidence: join image_sources with %s: %w", join.table, collectErr)
		}
	}
	return anchors, nil
}

// validateLegacyMappingEvidence validates the operator-confirmed mapping. It must
// be complete (every stored index mapped), point at configured upstreams, and be
// injective.
func validateLegacyMappingEvidence(evidence *legacyMigrationEvidence, inventory legacyInventory, upstreamIDs []string) (map[int]string, error) {
	if evidence.Schema != legacyMappingEvidenceSchema {
		return nil, fmt.Errorf("schema = %d, want %d", evidence.Schema, legacyMappingEvidenceSchema)
	}
	if !evidence.Confirmed {
		return nil, errors.New("confirmed is not true; an unconfirmed template must never be used")
	}
	configured := make(map[string]bool, len(upstreamIDs))
	for _, id := range upstreamIDs {
		configured[id] = true
	}
	provided := map[int]string{}
	for rawIndex, serverID := range evidence.LegacyIndexToServerID {
		index, err := strconv.Atoi(strings.TrimSpace(rawIndex))
		if err != nil {
			return nil, fmt.Errorf("legacyIndexToServerId has a non-integer key %q", rawIndex)
		}
		if index < 0 || index >= len(upstreamIDs) {
			return nil, fmt.Errorf("legacyIndexToServerId[%d] is outside the %d configured upstream(s)", index, len(upstreamIDs))
		}
		if !configured[serverID] {
			return nil, fmt.Errorf("legacyIndexToServerId[%d] = %q is not the id of a configured upstream", index, serverID)
		}
		provided[index] = serverID
	}
	byServerID := map[string]int{}
	indexes := make([]int, 0, len(provided))
	for index := range provided {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		serverID := provided[index]
		if previous, ok := byServerID[serverID]; ok {
			return nil, fmt.Errorf("legacyIndexToServerId maps stored indexes %d and %d to the same server id %q", previous, index, serverID)
		}
		byServerID[serverID] = index
	}
	mapping := make(map[int]string, len(inventory.usedIndexes))
	for _, index := range inventory.usedIndexes {
		serverID, ok := provided[index]
		if !ok {
			var rows int64
			for _, usage := range inventory.tables {
				rows += usage.perIndex[index]
			}
			return nil, fmt.Errorf("legacyIndexToServerId does not map stored index %d (%d row(s))", index, rows)
		}
		mapping[index] = serverID
	}
	return mapping, nil
}

// backupLegacyDatabase takes a consistent SQLite snapshot of the pre-migration
// database next to the live file. VACUUM INTO reads the database through the same
// connection, so it includes committed rows that still live only in the WAL (a
// plain copy of the main file would lose them).
//
// The snapshot name is unique (timestamp + random suffix, and VACUUM INTO refuses
// to overwrite an existing file), it is re-opened and verified independently, and
// any failure aborts the migration with the legacy schema intact. There is no path
// that silently skips the backup.
func backupLegacyDatabase(db *sqliteDB, dbPath string, expectedTableCounts map[string]int64, logger *Logger) (string, error) {
	if db == nil {
		return "", errors.New("snapshot the legacy database before migration: nil database handle")
	}
	if strings.TrimSpace(dbPath) == "" {
		return "", errors.New("snapshot the legacy database before migration: the database has no file path; refusing to rewrite the schema without a durable pre-migration snapshot")
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		candidate := nextLegacyBackupPath(dbPath)
		if _, statErr := os.Stat(candidate); statErr == nil {
			lastErr = fmt.Errorf("candidate snapshot path %s already exists", candidate)
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf("snapshot the legacy database before migration: %w", statErr)
		}
		vacuumErr := db.withWriteLock(func() error {
			return db.execParams("VACUUM INTO ?", candidate)
		})
		if vacuumErr != nil {
			lastErr = vacuumErr
			// VACUUM INTO refuses to overwrite; a collision (however unlikely with a
			// timestamp+random name) retries with a fresh name instead of reusing or
			// skipping the snapshot.
			if strings.Contains(strings.ToLower(vacuumErr.Error()), "already exists") {
				continue
			}
			return "", fmt.Errorf("snapshot the legacy database before migration (VACUUM INTO %s): %w", candidate, vacuumErr)
		}
		if err := finalizeLegacyBackup(candidate, expectedTableCounts); err != nil {
			_ = os.Remove(candidate)
			return "", fmt.Errorf("pre-migration snapshot %s failed verification: %w", candidate, err)
		}
		syncParentDir(filepath.Dir(candidate))
		if logger != nil {
			logger.Warnf("legacy database snapshot written before the server_id migration: %s", candidate)
		}
		return candidate, nil
	}
	return "", fmt.Errorf("snapshot the legacy database before migration: could not allocate a unique snapshot file next to %s: %w", dbPath, lastErr)
}

// nextLegacyBackupPath returns a name that does not exist as far as the caller can
// tell; VACUUM INTO's own refusal to overwrite is the final uniqueness check.
func nextLegacyBackupPath(dbPath string) string {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	return dbPath + ".legacy-backup-" + stamp + "-" + randomHex(4)
}

// finalizeLegacyBackup tightens permissions, flushes the snapshot to disk, and
// verifies it can be opened independently with the expected content.
func finalizeLegacyBackup(backupPath string, expectedTableCounts map[string]int64) error {
	if err := os.Chmod(backupPath, PrivateFileMode()); err != nil {
		return fmt.Errorf("chmod snapshot: %w", err)
	}
	snapshot, err := os.OpenFile(backupPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open snapshot for sync: %w", err)
	}
	if err := snapshot.Sync(); err != nil {
		_ = snapshot.Close()
		return fmt.Errorf("sync snapshot: %w", err)
	}
	if err := snapshot.Close(); err != nil {
		return fmt.Errorf("close snapshot: %w", err)
	}
	return verifyLegacyDatabaseSnapshot(backupPath, expectedTableCounts)
}

// verifyLegacyDatabaseSnapshot opens the snapshot as an independent SQLite
// database: integrity check, schema readability, and row counts equal to the
// source for every source table. This is what makes the snapshot usable for
// recovery instead of a file that merely exists.
func verifyLegacyDatabaseSnapshot(backupPath string, expectedTableCounts map[string]int64) error {
	snapshot, err := openSQLite(backupPath)
	if err != nil {
		return fmt.Errorf("open snapshot as an independent database: %w", err)
	}
	defer func() { _ = closeSQLite(snapshot) }()
	integrity, err := snapshot.queryText("PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(integrity), "ok") {
		return fmt.Errorf("integrity_check = %q, want ok", integrity)
	}
	tables, err := func() ([]string, error) {
		var names []string
		err := snapshot.withReadLock(func() error {
			var inner error
			names, inner = listSchemaTables(snapshot)
			return inner
		})
		return names, err
	}()
	if err != nil {
		return fmt.Errorf("read snapshot schema: %w", err)
	}
	if len(tables) == 0 {
		return errors.New("snapshot exposes no readable table in sqlite_master")
	}
	// Check every source table, not just the ones the snapshot happens to list: a
	// missing table must fail verification instead of being skipped.
	for table, expected := range expectedTableCounts {
		if !safeSQLIdentifier(table) {
			continue
		}
		var got int64
		readErr := snapshot.withReadLock(func() error {
			var inner error
			got, inner = tableRowCountLocked(snapshot, table)
			return inner
		})
		if readErr != nil {
			return fmt.Errorf("count %s in snapshot: %w", table, readErr)
		}
		if got != expected {
			return fmt.Errorf("table %s holds %d row(s) in the snapshot, %d in the source", table, got, expected)
		}
	}
	return nil
}

// rewriteLegacyServerIndexTables performs the destructive rewrite inside the
// caller's write transaction. Every copied row must resolve through the proven
// mapping; a row that does not is an error that rolls the whole transaction back
// (there is no synthetic "server-N" fallback any more).
func rewriteLegacyServerIndexTables(db *sqliteDB, inventory legacyInventory, proof *legacyIndexProof, logger *Logger) error {
	if err := db.exec(`
		CREATE TEMP TABLE IF NOT EXISTS temp_server_index_map (
			server_index INTEGER PRIMARY KEY,
			server_id TEXT NOT NULL
		);
		DELETE FROM temp_server_index_map;
	`); err != nil {
		return fmt.Errorf("create temp index map: %w", err)
	}
	indexes := make([]int, 0, len(proof.mapping))
	for index := range proof.mapping {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if err := db.execParams(
			"INSERT OR REPLACE INTO temp_server_index_map (server_index, server_id) VALUES (?, ?)",
			index, proof.mapping[index],
		); err != nil {
			return fmt.Errorf("populate temp index map: %w", err)
		}
	}

	if usage, exists := inventory.table("id_mappings"); exists {
		if err := replaceLegacyTableRows(db, usage, `
			CREATE TABLE id_mappings_new (
				virtual_id TEXT PRIMARY KEY,
				original_id TEXT NOT NULL,
				server_id TEXT NOT NULL
			);
			INSERT INTO id_mappings_new (virtual_id, original_id, server_id)
			SELECT m.virtual_id, m.original_id, t.server_id
			FROM id_mappings m
			JOIN temp_server_index_map t ON m.server_index = t.server_index;
		`, `
			DROP TABLE id_mappings;
			ALTER TABLE id_mappings_new RENAME TO id_mappings;
			CREATE INDEX IF NOT EXISTS idx_original ON id_mappings(original_id, server_id);
		`); err != nil {
			return err
		}
	}

	if usage, exists := inventory.table("id_additional_instances"); exists {
		if err := replaceLegacyTableRows(db, usage, `
			CREATE TABLE id_additional_instances_new (
				virtual_id TEXT NOT NULL,
				original_id TEXT NOT NULL,
				server_id TEXT NOT NULL,
				UNIQUE(virtual_id, original_id, server_id)
			);
			INSERT INTO id_additional_instances_new (virtual_id, original_id, server_id)
			SELECT a.virtual_id, a.original_id, t.server_id
			FROM id_additional_instances a
			JOIN temp_server_index_map t ON a.server_index = t.server_index;
		`, `
			DROP TABLE id_additional_instances;
			ALTER TABLE id_additional_instances_new RENAME TO id_additional_instances;
		`); err != nil {
			return err
		}
	}

	if usage, exists := inventory.table("user_servers"); exists {
		if err := replaceLegacyTableRows(db, usage, `
			CREATE TABLE user_servers_new (
				user_id TEXT NOT NULL,
				server_id TEXT NOT NULL,
				PRIMARY KEY (user_id, server_id),
				FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
			);
			INSERT INTO user_servers_new (user_id, server_id)
			SELECT u.user_id, t.server_id
			FROM user_servers u
			JOIN temp_server_index_map t ON u.server_index = t.server_index;
		`, `
			DROP TABLE user_servers;
			ALTER TABLE user_servers_new RENAME TO user_servers;
		`); err != nil {
			return err
		}
	}

	if usage, exists := inventory.table("user_watch_progress"); exists {
		userCol, nameCol, lastPlayedCol, err := legacyWatchProgressColumns(db)
		if err != nil {
			return err
		}
		createSQL := fmt.Sprintf(`
			CREATE TABLE user_watch_progress_new (
				proxy_user_id TEXT NOT NULL,
				virtual_item_id TEXT NOT NULL,
				server_id TEXT NOT NULL,
				original_item_id TEXT NOT NULL DEFAULT '',
				item_type TEXT NOT NULL DEFAULT '',
				series_virtual_id TEXT NOT NULL DEFAULT '',
				series_original_id TEXT NOT NULL DEFAULT '',
				series_name TEXT NOT NULL DEFAULT '',
				parent_index_number INTEGER NOT NULL DEFAULT 0,
				index_number INTEGER NOT NULL DEFAULT 0,
				name TEXT NOT NULL DEFAULT '',
				production_year INTEGER NOT NULL DEFAULT 0,
				provider_tmdb TEXT NOT NULL DEFAULT '',
				position_ticks INTEGER NOT NULL DEFAULT 0,
				runtime_ticks INTEGER NOT NULL DEFAULT 0,
				played INTEGER NOT NULL DEFAULT 0,
				is_favorite INTEGER NOT NULL DEFAULT 0,
				last_played INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (proxy_user_id, virtual_item_id)
			);
			INSERT INTO user_watch_progress_new (
				proxy_user_id, virtual_item_id, server_id,
				original_item_id, item_type, series_virtual_id,
				series_original_id, series_name, parent_index_number,
				index_number, name, production_year,
				provider_tmdb, position_ticks, runtime_ticks,
				played, is_favorite, last_played
			)
			SELECT %[1]s, w.virtual_item_id, t.server_id,
				   COALESCE(w.original_item_id, ''),
				   COALESCE(w.item_type, ''),
				   COALESCE(w.series_virtual_id, ''),
				   COALESCE(w.series_original_id, ''),
				   COALESCE(w.series_name, ''),
				   COALESCE(w.parent_index_number, 0),
				   COALESCE(w.index_number, 0),
				   COALESCE(%[2]s, ''),
				   COALESCE(w.production_year, 0),
				   COALESCE(w.provider_tmdb, ''),
				   COALESCE(w.position_ticks, 0),
				   COALESCE(w.runtime_ticks, 0),
				   COALESCE(w.played, 0),
				   COALESCE(w.is_favorite, 0),
				   COALESCE(%[3]s, 0)
			FROM user_watch_progress w
			JOIN temp_server_index_map t ON w.server_index = t.server_index;
		`, userCol, nameCol, lastPlayedCol)
		if err := replaceLegacyTableRows(db, usage, createSQL, `
			DROP TABLE user_watch_progress;
			ALTER TABLE user_watch_progress_new RENAME TO user_watch_progress;
			CREATE INDEX IF NOT EXISTS idx_watch_user ON user_watch_progress(proxy_user_id);
			CREATE INDEX IF NOT EXISTS idx_watch_user_series ON user_watch_progress(proxy_user_id, series_name);
		`); err != nil {
			return err
		}
	}

	if err := db.exec("DROP TABLE IF EXISTS temp_server_index_map;"); err != nil && logger != nil {
		logger.Warnf("db migration: drop temp_server_index_map: %v", err)
	}
	return nil
}

// legacyWatchProgressColumns probes the optional legacy column spellings. A probe
// error is not the same as a missing column: it is reported so the migration fails
// loudly instead of selecting from a column that may not exist.
func legacyWatchProgressColumns(db *sqliteDB) (userCol, nameCol, lastPlayedCol string, err error) {
	userCol, nameCol, lastPlayedCol = "proxy_user_id", "name", "last_played"
	probes := []struct {
		column  string
		missing string
		target  *string
	}{
		{"proxy_user_id", "user_id", &userCol},
		{"name", "COALESCE(item_name, '')", &nameCol},
		{"last_played", "0", &lastPlayedCol},
	}
	for _, probe := range probes {
		found, probeErr := tableHasColumn(db, "user_watch_progress", probe.column)
		if probeErr != nil {
			return "", "", "", fmt.Errorf("db migration: probe user_watch_progress.%s: %w", probe.column, probeErr)
		}
		if !found {
			*probe.target = probe.missing
		}
	}
	return userCol, nameCol, lastPlayedCol, nil
}

// replaceLegacyTableRows creates the server_id table, copies every legacy row
// through the proven mapping, and requires the copied row count to equal the
// source row count before the old table is dropped.
func replaceLegacyTableRows(db *sqliteDB, usage legacyTableUsage, createAndCopySQL, replaceSQL string) error {
	if err := db.exec(createAndCopySQL); err != nil {
		return fmt.Errorf("migrate %s: %w", usage.name, err)
	}
	if copied := int64(db.changes()); copied != usage.rows {
		return fmt.Errorf("migrate %s: copied %d row(s), expected %d; legacy rows must all resolve through the proven index mapping", usage.name, copied, usage.rows)
	}
	if err := db.exec(replaceSQL); err != nil {
		return fmt.Errorf("migrate %s: %w", usage.name, err)
	}
	replaced, err := tableRowCountLocked(db, usage.name)
	if err != nil {
		return fmt.Errorf("migrate %s: %w", usage.name, err)
	}
	if replaced != usage.rows {
		return fmt.Errorf("migrate %s: table holds %d row(s) after the rewrite, expected %d", usage.name, replaced, usage.rows)
	}
	return nil
}

// safeSQLIdentifier accepts the identifier shape this package uses for its own
// table/column names. PRAGMA statements cannot bind identifiers, so the name is
// interpolated; every caller passes a literal today, and this check keeps a
// future caller from turning a constant into injected SQL.
func safeSQLIdentifier(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		allowed := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
		if !allowed {
			return false
		}
	}
	return true
}
