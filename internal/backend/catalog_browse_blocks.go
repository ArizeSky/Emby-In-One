package backend

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"io"
	"slices"
	"strings"
)

// Unpacked members own their JSON. Packed members share one immutable DEFLATE
// stream and index the decoded bytes. IDs are available without inflating it.
type catalogBrowseMember struct {
	id       string
	raw      []byte
	from, to uint32
}

const (
	browseBlockMembers = 128
	browseBlockBytes   = 256 << 10
)

type browseEncoder struct {
	input  []byte
	output bytes.Buffer
	writer *flate.Writer
}

// Keep raw JSON when compression would cost more. The writer and its scratch
// space belong to one Put; only the tight copy of the stream survives it.
func (e *browseEncoder) pack(members []catalogBrowseMember, size int) int {
	if len(members) < 2 || size > browseBlockBytes || size < 1024 {
		return size
	}
	e.input = e.input[:0]
	for _, m := range members {
		e.input = append(e.input, m.raw...)
	}
	e.output.Reset()
	if e.writer == nil {
		w, err := flate.NewWriter(&e.output, flate.BestSpeed)
		if err != nil {
			return size
		}
		e.writer = w
	} else {
		e.writer.Reset(&e.output)
	}
	if _, err := e.writer.Write(e.input); err != nil {
		return size
	}
	if err := e.writer.Close(); err != nil {
		return size
	}
	if e.output.Len() >= size {
		return size
	}
	return e.output.Len()
}

func (e *browseEncoder) publish(members []catalogBrowseMember) {
	data := bytes.Clone(e.output.Bytes())
	var offset uint32
	for i := range members {
		m := &members[i]
		if len(m.raw) == 0 {
			continue
		}
		end := offset + uint32(len(m.raw))
		m.raw, m.from, m.to = data, offset, end
		offset = end
	}
}

// Split only the budget boundary block. Both halves reuse the original JSON;
// a rejected suffix cannot enter the digest or retain a reference to the round.
func (e *browseEncoder) fit(members []catalogBrowseMember, charges []int64, budget int64) (int, int64) {
	if len(members) == 0 || budget <= 0 || charges[0] > budget {
		return 0, 0
	}
	var size int
	var overhead int64
	for i, m := range members {
		size += len(m.raw)
		overhead += charges[i]
	}
	if overhead <= budget {
		packed := e.pack(members, size)
		if cost := overhead + int64(packed); cost <= budget {
			if packed < size {
				e.publish(members)
			}
			return len(members), cost
		}
	}
	if len(members) == 1 {
		return 0, 0
	}
	mid := len(members) / 2
	n, cost := e.fit(members[:mid], charges[:mid], budget)
	if n < mid {
		return n, cost
	}
	k, rest := e.fit(members[mid:], charges[mid:], budget-cost)
	return n + k, cost + rest
}

type browsePrefix struct {
	members        []catalogBrowseMember
	bytes          int64
	related        []string
	relatedPartial bool
}

// Only kept series IDs participate in the alias digest. Record the prefix
// state at each position so even a split block can be truncated precisely.
func freezeBrowsePrefix(items []map[string]any, limit int, budget int64, aliases, compress bool) browsePrefix {
	items = items[:min(len(items), limit)]
	out := browsePrefix{members: make([]catalogBrowseMember, 0, len(items))}
	seen := map[string]bool{}
	var encoder browseEncoder
	var charges [browseBlockMembers]int64
	var relatedCounts [browseBlockMembers]int
	var carryMember catalogBrowseMember
	var carryCharge int64
	var hasCarry bool
	for len(out.members) < len(items) {
		start := len(out.members)
		prior := len(out.related)
		size := 0
		for i, item := range items[start:] {
			var m catalogBrowseMember
			var baseCharge int64
			if hasCarry {
				m, baseCharge, hasCarry = carryMember, carryCharge, false
			} else {
				raw, err := json.Marshal(item)
				m = catalogBrowseMember{id: itemID(item), raw: raw}
				baseCharge = 64
				if err != nil {
					m = catalogBrowseMember{}
					baseCharge += int64(len(item)) * 32
				}
			}
			// Keep multi-item blocks within browseBlockBytes so pack() can
			// compress them instead of falling back to raw JSON on overshoot.
			if compress && i > 0 && size+len(m.raw) > browseBlockBytes {
				carryMember, carryCharge, hasCarry = m, baseCharge, true
				break
			}
			charges[i] = baseCharge
			if aliases {
				series, _ := item["SeriesId"].(string)
				if id := strings.TrimSpace(series); id != "" && !seen[id] && len(out.related) <= catalogBrowseMaxAliasRelated {
					if len(out.related) < catalogBrowseMaxAliasRelated {
						charges[i] += int64(len(id)) + 16
					}
					// One extra ID is a sentinel for an unverifiable digest.
					seen[id] = true
					out.related = append(out.related, id)
				}
			}
			relatedCounts[i] = len(out.related)
			out.members = append(out.members, m)
			size += len(m.raw)
			if !compress || i+1 == browseBlockMembers || size >= browseBlockBytes {
				break
			}
		}
		block := out.members[start:]
		n, cost := encoder.fit(block, charges[:len(block)], budget-out.bytes)
		out.bytes += cost
		if n < len(block) {
			if n > 0 {
				prior = relatedCounts[n-1]
			}
			clear(out.related[prior:])
			out.related = out.related[:prior]
			clear(block[n:])
			out.members = out.members[:start+n]
			break
		}
	}
	if cap(out.members)-len(out.members) > browseBlockMembers {
		out.members = slices.Clone(out.members)
	}
	if len(out.related) > catalogBrowseMaxAliasRelated {
		out.relatedPartial = true
		clear(out.related[catalogBrowseMaxAliasRelated:])
		out.related = out.related[:catalogBrowseMaxAliasRelated]
	}
	return out
}

// Decode one page outside the store lock. Each reader retains at most one
// decoded block, even across gaps left by family deduplication.
func decodeBrowseMembers(members []catalogBrowseMember) ([]map[string]any, error) {
	if len(members) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, len(members))
	var last *byte
	var buf bytes.Buffer
	var reader io.ReadCloser
	for i, m := range members {
		raw := m.raw
		if m.to != 0 {
			if len(raw) == 0 || m.from > m.to {
				return nil, io.ErrUnexpectedEOF
			}
			if last != &raw[0] {
				last = &raw[0]
				buf.Reset()
				if reader == nil {
					reader = flate.NewReader(bytes.NewReader(raw))
				} else if err := reader.(flate.Resetter).Reset(bytes.NewReader(raw), nil); err != nil {
					return nil, err
				}
				if _, err := buf.ReadFrom(reader); err != nil {
					return nil, err
				}
				if err := reader.Close(); err != nil {
					return nil, err
				}
			}
			if int(m.to) > buf.Len() {
				return nil, io.ErrUnexpectedEOF
			}
			raw = buf.Bytes()[m.from:m.to]
		}
		if raw != nil {
			if err := json.Unmarshal(raw, &out[i]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
