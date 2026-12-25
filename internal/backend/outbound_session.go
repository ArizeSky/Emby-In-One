package backend

import (
	"maps"
	"net/url"
	"strings"
)

// The login SessionInfo.Id is local. Only the session registry can prove
// that a SessionId belongs to this upstream, even if it looks like an Emby ID.
func (s *IDStore) upstreamSessionID(value, server string) string {
	if s == nil || value == "" {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry := s.virtualToOriginal[value]
	if entry == nil {
		entry = s.virtualToOriginal[s.originalToVirtual[compositeKey(value, server)]]
	}
	if entry != nil && entry.kind == sessionMapping && s.serverIDLocked(entry.server) == server {
		return entry.OriginalID
	}
	return ""
}

func (s *IDStore) outboundQueue(value any, server string) []any {
	var out []any
	for _, item := range asItems(value) {
		id := jsonStringField(item, "Id")
		if id == "" {
			continue
		}
		translated, local := wireID(s, server, id)
		if translated == "" || !local && s.existingVirtualID(id, server) == "" {
			continue
		}
		row := maps.Clone(item)
		for key, raw := range row {
			switch strings.ToLower(key) {
			case "id":
				row[key] = translated
			case "playlistitemid", "playlistid":
				if v, _ := raw.(string); localWirePrefix(v) {
					delete(row, key)
				}
			case "item", "nowplayingitem":
				delete(row, key)
			}
		}
		out = append(out, row)
	}
	return out
}

// Native, strict and compatibility reports share this outbound copy. Local
// progress ownership and concurrency accounting still use the original fields.
func (a *App) sessionWireBody(server string, body any) any {
	if raw, ok := body.(*rawRequestBody); ok && raw != nil && strings.HasPrefix(raw.contentType, "application/x-www-form-urlencoded") {
		if fields, err := url.ParseQuery(string(raw.data)); err == nil {
			projected := *raw
			projected.data = []byte(a.sessionWireValues(server, fields).Encode())
			return &projected
		}
	}
	input, ok := body.(map[string]any)
	if !ok {
		return body
	}
	out := maps.Clone(input)
	for key, value := range input {
		switch strings.ToLower(key) {
		case "sessionid":
			if session := a.IDStore.upstreamSessionID(playbackStringField(input, key), server); session != "" {
				out[key] = session
			} else {
				delete(out, key)
			}
		case "item", "nowplayingitem":
			delete(out, key)
		case "playlistitemid", "playlistid":
			if v, _ := value.(string); localWirePrefix(v) {
				delete(out, key)
			}
		case "nowplayingqueue":
			if rows := a.IDStore.outboundQueue(value, server); len(rows) > 0 {
				out[key] = rows
			} else {
				delete(out, key)
			}
		}
	}
	return out
}

// Queries and forms cannot carry a translatable queue or item object.
func (a *App) sessionWireValues(server string, values url.Values) url.Values {
	out := cloneValues(values)
	for key := range out {
		switch strings.ToLower(key) {
		case "sessionid":
			a.translateSessionValue(server, out, key)
		case "item", "nowplayingitem", "nowplayingqueue":
			delete(out, key)
		}
	}
	return out
}

// Capabilities name the reporting session in Id, not SessionId.
func (a *App) capabilityWireQuery(server string, query url.Values) url.Values {
	out := cloneValues(query)
	for key := range out {
		if strings.EqualFold(key, "Id") || strings.EqualFold(key, "SessionId") {
			a.translateSessionValue(server, out, key)
		}
	}
	return out
}

func (a *App) translateSessionValue(server string, values url.Values, key string) {
	if session := a.IDStore.upstreamSessionID(values.Get(key), server); session != "" {
		values[key] = []string{session}
	} else {
		delete(values, key)
	}
}

// A previous playback may have used another copy. Never offer its session
// to a server that has no mapping for it.
func translateCurrentPlaySession(body map[string]any, server string, store *IDStore) {
	for key, value := range body {
		if !strings.EqualFold(key, "CurrentPlaySessionId") {
			continue
		}
		id, ok := value.(string)
		if !ok {
			continue
		}
		if translated, local := wireID(store, server, id); local {
			if translated != "" {
				body[key] = translated
			} else {
				delete(body, key)
			}
		}
	}
}
