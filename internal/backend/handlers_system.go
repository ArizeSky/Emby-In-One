package backend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeJSONBody(r *http.Request, out any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(r.Body)
	return decoder.Decode(out)
}

// maxStrictAdminJSONBytes bounds one admin write body before it is buffered for
// strict validation. The global body limit is 2 MiB; admin writes are tiny.
const maxStrictAdminJSONBytes = 1 << 20

// decodeStrictAdminJSON is the admin-write contract (review AT-10): exactly one
// bounded JSON object, no trailing tokens, no duplicate keys and no unknown
// fields. Keys are compared case-sensitively for "unknown field" and
// case-insensitively only while detecting duplicates and aliasing, so a client
// cannot smuggle the same field twice under different casing. Explicit null and
// omitted pointers keep their existing PATCH semantics: they are a valid body,
// interpreted by the handler.
func decodeStrictAdminJSON(r *http.Request, out any) error {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStrictAdminJSONBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxStrictAdminJSONBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxStrictAdminJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return io.ErrUnexpectedEOF
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("request body must be a single JSON object")
	}
	if err := rejectDuplicateJSONKeys(trimmed); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	// Decode reads exactly one value; a successful Token() (anything other than
	// io.EOF) means bytes followed it, i.e. the body carried trailing content.
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("request body has trailing content")
	}
	return nil
}

// rejectDuplicateJSONKeys walks the raw JSON and rejects a repeated key in the
// same object. The top level additionally rejects case aliases ("Username" and
// "username"), because encoding/json maps keys case-insensitively and would
// otherwise let the last one silently win.
func rejectDuplicateJSONKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var scanValue func(decoder *json.Decoder, topLevel bool) error
	scanObject := func(decoder *json.Decoder, topLevel bool) error {
		seenExact := map[string]bool{}
		seenFolded := map[string]bool{}
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := token.(string)
			if !ok {
				return fmt.Errorf("invalid JSON object key")
			}
			if seenExact[key] {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seenExact[key] = true
			folded := strings.ToLower(key)
			if seenFolded[folded] {
				return fmt.Errorf("duplicate JSON key alias %q", key)
			}
			seenFolded[folded] = true
			if err := scanValue(decoder, false); err != nil {
				return err
			}
		}
		_, err := decoder.Token() // closing brace
		return err
	}
	scanValue = func(decoder *json.Decoder, topLevel bool) error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			return scanObject(decoder, topLevel)
		case '[':
			for decoder.More() {
				if err := scanValue(decoder, false); err != nil {
					return err
				}
			}
			_, err := decoder.Token()
			return err
		}
		return nil
	}
	if err := scanValue(decoder, true); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("request body has trailing content")
	}
	return nil
}

func (a *App) handleSystemInfoPublic(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress":                         a.requestOrigin(r),
		"ServerName":                           cfg.Server.Name,
		"Version":                              "4.7.14.0",
		"ProductName":                          "Emby Server",
		"Id":                                   cfg.Server.ID,
		"StartupWizardCompleted":               true,
		"OperatingSystem":                      "Linux",
		"CanSelfRestart":                       false,
		"CanLaunchWebBrowser":                  false,
		"HasUpdateAvailable":                   false,
		"SupportsAutoRunAtStartup":             false,
		"HardwareAccelerationRequiresPremiere": false,
	})
}

func (a *App) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress":                         a.requestOrigin(r),
		"WanAddress":                           "",
		"ServerName":                           cfg.Server.Name,
		"Version":                              "4.7.14.0",
		"ProductName":                          "Emby Server",
		"Id":                                   cfg.Server.ID,
		"StartupWizardCompleted":               true,
		"OperatingSystem":                      "Linux",
		"OperatingSystemDisplayName":           "Linux",
		"CanSelfRestart":                       false,
		"CanLaunchWebBrowser":                  false,
		"HasUpdateAvailable":                   false,
		"SupportsAutoRunAtStartup":             false,
		"SystemUpdateLevel":                    "Release",
		"HardwareAccelerationRequiresPremiere": false,
		"HasPendingRestart":                    false,
		"IsShuttingDown":                       false,
		"TranscodingTempPath":                  "/tmp",
		"LogPath":                              "/tmp",
		"InternalMetadataPath":                 "/tmp",
		"CachePath":                            "/tmp",
		"ProgramDataPath":                      "/tmp",
		"ItemsByNamePath":                      "/tmp",
	})
}

func (a *App) handleSystemEndpoint(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"IsLocal": false, "IsInNetwork": false})
}

// Dual-cache budget constants are the single source of truth for the web
// player's strict-admission path. They mirror the vendor validation rules:
// ioBytes + demuxBytes < maxBytes, and maxPacketBytes < demuxBytes. The MSE
// byte budget is derived by the vendor as maxBytes - ioBytes - demuxBytes
// (= 240,000,000). The web player falls back to these same values only when
// an older backend omits the dualCacheBudget field.
const (
	dualCacheMaxBytes          = 300_000_000
	dualCacheIOBytes           = 12_000_000
	dualCacheDemuxBytes        = 48_000_000
	dualCacheMaxPacketBytes    = 16_000_000
	dualCacheMaxForwardSeconds = 120
)

// handlePlaybackFeatures reports the web-player feature flags derived from the
// authoritative config. Like /System/Info, the route is registered behind
// requireAuth, so the client must send its token. The dual-cache flag is
// opt-in: the default (absent key) keeps baseline playback, and the client
// treats a missing field as off.
// dualCacheBudget is always reported alongside the flag so the client uses the
// server-controlled budget instead of its own hardcoded copy.
func (a *App) handlePlaybackFeatures(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"dualCache":  cfg.Playback.DualCacheEnabled,
		"watchParty": cfg.Playback.WatchPartyEnabled,
		"dualCacheBudget": map[string]any{
			"maxBytes":          dualCacheMaxBytes,
			"ioBytes":           dualCacheIOBytes,
			"demuxBytes":        dualCacheDemuxBytes,
			"maxPacketBytes":    dualCacheMaxPacketBytes,
			"maxForwardSeconds": dualCacheMaxForwardSeconds,
		},
	})
}

func (a *App) handleSystemPing(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte("Emby-In-One"))
}

func (a *App) handleRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, rootPageHTML)
}
