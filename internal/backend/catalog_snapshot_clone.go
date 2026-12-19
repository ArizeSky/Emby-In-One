package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"unicode/utf8"
)

// cloneCatalogRawItems returns a deep copy of raw upstream items. The scanner's
// merge, image carryover and parental stages mutate maps and nested slices, so
// returning the cached maps directly would let one request poison every later
// request (plan Step 3).
func cloneCatalogRawItems(items []map[string]any) []map[string]any {
	if items == nil {
		return nil
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		out[i] = cloneCatalogRawMap(item)
	}
	return out
}

func cloneCatalogRawMap(item map[string]any) map[string]any {
	if item == nil {
		return nil
	}
	out := make(map[string]any, len(item))
	for key, value := range item {
		out[key] = cloneCatalogRawValue(value)
	}
	return out
}

func cloneCatalogRawValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneCatalogRawMap(typed)
	case []any:
		if typed == nil {
			return []any(nil)
		}
		out := make([]any, len(typed))
		for i, entry := range typed {
			out[i] = cloneCatalogRawValue(entry)
		}
		return out
	case []map[string]any:
		return cloneCatalogRawItems(typed)
	case []string:
		return append([]string(nil), typed...)
	case []int:
		return append([]int(nil), typed...)
	case []int64:
		return append([]int64(nil), typed...)
	case []float64:
		return append([]float64(nil), typed...)
	case []bool:
		return append([]bool(nil), typed...)
	default:
		// JSON-decoded scalars (string, float64, bool, nil, json.Number) are
		// immutable. Unknown values are kept as-is rather than reflect-cloned:
		// the upstream decoder never produces mutable pointers here.
		return value
	}
}

// catalogSnapshotPageFingerprint identifies page membership, not the whole raw
// payload, so an upstream that ignores StartIndex is detected even when metadata
// in the repeated items changes between calls. Pages without IDs fall back to a
// canonical JSON hash.
func catalogSnapshotPageFingerprint(items []map[string]any) string {
	hash := sha256.New()
	ids := make([]string, len(items))
	allIDs := true
	for i, item := range items {
		id, _ := item["Id"].(string)
		if id == "" {
			allIDs = false
			break
		}
		ids[i] = id
	}
	if allIDs {
		hash.Write([]byte("ids\n"))
		for _, id := range ids {
			hash.Write([]byte(id))
			hash.Write([]byte{0})
		}
	} else {
		raw, err := json.Marshal(items)
		if err != nil {
			raw = []byte("unserializable")
		}
		hash.Write([]byte("json\n"))
		hash.Write(raw)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// jsonStringBytes follows encoding/json's default HTML-safe string quoting.
func jsonStringBytes(s string) int64 {
	n := int64(2)
	for len(s) > 0 {
		c := s[0]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s)
			if size == 1 {
				// Go versions differ on literal vs escaped replacement runes.
				// Upstream JSON is already UTF-8, so only unusual local values
				// need the encoder for this suffix.
				tail, _ := json.Marshal(s)
				return n + int64(len(tail)) - 2
			}
			if r == '\u2028' || r == '\u2029' {
				n += 6
			} else {
				n += int64(size)
			}
			s = s[size:]
			continue
		}
		s = s[1:]
		switch c {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			n += 2
		default:
			if c < 0x20 || c == '<' || c == '>' || c == '&' {
				n += 6
			} else {
				n++
			}
		}
	}
	return n
}

// Count the serialized JSON page without building a second page-sized buffer.
func measureCatalogRawItems(items []map[string]any) int64 {
	if items == nil {
		return 0
	}
	var m catalogRawMeasure
	m.size = 2 + int64(max(len(items)-1, 0))
	for _, item := range items {
		m.measureMap(item)
	}
	return m.size
}

type catalogRawMeasure struct {
	size    int64
	scratch [32]byte
}

func (m *catalogRawMeasure) measureMap(item map[string]any) {
	if item == nil {
		m.size += 4
		return
	}
	m.size += 2 + int64(max(len(item)-1, 0))
	for key, value := range item {
		m.size += jsonStringBytes(key) + 1
		m.measureValue(value)
	}
}

func (m *catalogRawMeasure) measureValue(value any) {
	switch typed := value.(type) {
	case map[string]any:
		m.measureMap(typed)
	case []any:
		if typed == nil {
			m.size += 4
			return
		}
		m.size += 2 + int64(max(len(typed)-1, 0))
		for _, entry := range typed {
			m.measureValue(entry)
		}
	case string:
		m.size += jsonStringBytes(typed)
	case float64:
		abs := math.Abs(typed)
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			m.size = 1 << 62
			return
		}
		format := byte('f')
		if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
			format = 'e'
		}
		buf := strconv.AppendFloat(m.scratch[:0], typed, format, -1, 64)
		m.size += int64(len(buf))
		if n := len(buf); format == 'e' && buf[n-4] == 'e' && buf[n-3] == '-' && buf[n-2] == '0' {
			m.size--
		}
	case bool:
		if typed {
			m.size += 4
		} else {
			m.size += 5
		}
	case nil:
		m.size += 4
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			m.size = 1 << 62
			return
		}
		m.size += int64(len(raw))
	}
}
