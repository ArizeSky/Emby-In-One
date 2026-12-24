package backend

import (
	"errors"
	"net/http"
	"strings"
)

func (a *App) handleAdminIDMappingsRebuild(w http.ResponseWriter, _ *http.Request) {
	if a.IDStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "ID mapping storage is unavailable"})
		return
	}
	result, err := a.IDStore.RebuildDatabase()
	if err != nil {
		if result != nil && errors.Is(err, errIDStoreRebuildVacuum) {
			if a.StreamResources != nil {
				a.StreamResources.clear()
			}
			if a.Logger != nil {
				a.Logger.Warnf("ID mapping database cleared; compaction did not complete: %s", redactURLInError(err))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"success":           true,
				"vacuumed":          false,
				"warning":           "ID mapping state was rebuilt, but database compaction did not complete",
				"backupFile":        result.BackupFile,
				"clearedMappings":   result.ClearedMappings,
				"clearedAdditional": result.ClearedAdditional,
				"idMappings":        a.IDStore.Stats(),
			})
			return
		}
		if a.Logger != nil {
			// Redact any URLs from the diagnostic cause while keeping the failure
			// stage (rekey / sqlite / fs permission / conflict sentinel) visible.
			a.Logger.Errorf("ID mapping database rebuild failed: %s", rebuildDiagnosticReason(err))
		}
		status := http.StatusInternalServerError
		message := "ID mapping database rebuild failed"
		if errors.Is(err, errIDStoreNotPersistent) {
			status = http.StatusServiceUnavailable
			message = "ID mapping database is not persistent"
		}
		writeJSON(w, status, map[string]any{"error": message})
		return
	}
	if a.StreamResources != nil {
		a.StreamResources.clear()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"vacuumed":          result.Vacuumed,
		"backupFile":        result.BackupFile,
		"clearedMappings":   result.ClearedMappings,
		"clearedAdditional": result.ClearedAdditional,
		"idMappings":        a.IDStore.Stats(),
	})
}

// rebuildDiagnosticReason formats a rebuild failure for the admin log without
// exposing filesystem paths, SQL statements or upstream item IDs.
func rebuildDiagnosticReason(err error) string {
	switch {
	case errors.Is(err, errIDStoreNotPersistent):
		return "database-not-persistent"
	case errors.Is(err, errIDRebuildStateConflict):
		return "state-conflict"
	case errors.Is(err, errIDRebuildStateInvalidPlan):
		return "invalid-plan"
	case errors.Is(err, errIDRebuildStateUnmapped):
		return "unmapped-state-reference"
	case errors.Is(err, errIDStoreRebuildVacuum):
		return "vacuum-failed"
	}
	// Unwrap the operation wrapper to surface the concrete cause (SQLite error
	// code, permission error class, etc.) while stripping paths and URLs.
	var opErr *idStoreRebuildError
	if errors.As(err, &opErr) && opErr.cause != nil {
		return opErr.Error() + " (" + sanitizeRebuildCause(opErr.cause.Error()) + ")"
	}
	return redactURLInError(err)
}

func sanitizeRebuildCause(msg string) string {
	// Strip SQL statement text and absolute filesystem paths from diagnostics.
	msg = redactURLInError(errors.New(msg))
	if idx := strings.Index(msg, " near "); idx >= 0 {
		msg = msg[:idx]
	}
	fields := strings.Fields(msg)
	for i, f := range fields {
		if strings.HasPrefix(f, "/") || strings.Contains(f, "mappings.db") || strings.Contains(f, "config.yaml") {
			fields[i] = "<path>"
		}
	}
	return strings.Join(fields, " ")
}
