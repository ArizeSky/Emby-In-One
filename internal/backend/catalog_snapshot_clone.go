package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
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

// cloneCatalogRawItemsMeasured deep-copies a raw page and, in the same walk,
// estimates its JSON size for the store-wide byte guard. The estimate follows
// the encoded form (quotes, separators, number text) but ignores string
// escaping, so it replaces a full json.Marshal of every page that was only
// used to read its length.
func cloneCatalogRawItemsMeasured(items []map[string]any) ([]map[string]any, int64) {
	if items == nil {
		return nil, 0
	}
	var m catalogRawMeasure
	out := make([]map[string]any, len(items))
	m.size += 2 + int64(max(len(items)-1, 0))
	for i, item := range items {
		out[i] = m.cloneMap(item)
	}
	return out, m.size
}

type catalogRawMeasure struct {
	size    int64
	scratch [32]byte
}

func (m *catalogRawMeasure) cloneMap(item map[string]any) map[string]any {
	if item == nil {
		m.size += 4
		return nil
	}
	out := make(map[string]any, len(item))
	m.size += 2 + int64(max(len(item)-1, 0))
	for key, value := range item {
		m.size += int64(len(key)) + 3
		out[key] = m.cloneValue(value)
	}
	return out
}

func (m *catalogRawMeasure) cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return m.cloneMap(typed)
	case []any:
		if typed == nil {
			m.size += 4
			return []any(nil)
		}
		out := make([]any, len(typed))
		m.size += 2 + int64(max(len(typed)-1, 0))
		for i, entry := range typed {
			out[i] = m.cloneValue(entry)
		}
		return out
	case string:
		m.size += int64(len(typed)) + 2
		return typed
	case float64:
		m.size += int64(len(strconv.AppendFloat(m.scratch[:0], typed, 'g', -1, 64)))
		return typed
	case bool:
		m.size += 5
		return typed
	case nil:
		m.size += 4
		return nil
	case json.Number:
		m.size += int64(len(typed))
		return typed
	default:
		// Rare non-decoder shapes keep the exact encoded length.
		m.size += catalogSnapshotPayloadBytes([]map[string]any{{"": typed}}) - 6
		return cloneCatalogRawValue(typed)
	}
}

// catalogSnapshotPayloadBytes is the serialized raw size used by the 32 MiB
// store-wide guard. It intentionally measures the JSON form the cache retains,
// not Go map overhead.
func catalogSnapshotPayloadBytes(items []map[string]any) int64 {
	if len(items) == 0 {
		return 0
	}
	raw, err := json.Marshal(items)
	if err != nil {
		// Refusing a page we cannot measure is safer than admitting it to a
		// bounded store with an unknown size.
		return 1<<62 - 1
	}
	return int64(len(raw))
}
