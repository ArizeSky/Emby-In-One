package backend

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"slices"
	"sort"
)

// browseAliasFamilyDigest digests the alias family of every frozen member: each
// related public ID and its physical mappings. A new copy can change the family
// while its representative stays put, and two members that became one logical
// entry change it too, so a round whose families moved is refused.
//
// Families are written in member order, each once (a member already seen as an
// alias of an earlier one adds nothing). For a fixed member list that is the
// same equality the earlier sorted digest-of-digests answered, in one hashing
// pass. The digest only lives in memory, so its bytes need not match the old
// format.
func (a *App) browseAliasFamilyDigest(memberIDs []string) string {
	if a.IDStore == nil {
		return ""
	}
	store := a.IDStore
	store.mu.RLock()
	defer store.mu.RUnlock()

	w := browseDigestWriter{h: sha256.New()}
	seen := make(map[string]bool, len(memberIDs))
	for _, id := range memberIDs {
		if id == "" || seen[id] {
			continue
		}
		family := browseAliasFamilyLocked(store, id)
		w.count(len(family))
		for _, alias := range family {
			seen[alias] = true
			w.field(alias)
			w.pairs(store, store.virtualToOriginal[alias])
		}
	}
	return hex.EncodeToString(w.sum())
}

// browseAliasFamilyLocked returns the alias family of one member, the member
// first. Most members have one physical copy that no other entry references;
// they are answered without the breadth-first search and its allocations.
func browseAliasFamilyLocked(store *IDStore, id string) []string {
	entry := store.virtualToOriginal[id]
	if entry == nil {
		return []string{id}
	}
	if len(entry.OtherInstances) == 0 {
		related := store.originalIDToVirtual[entry.OriginalID]
		if len(related) == 0 || (len(related) == 1 && related[0] == id) {
			return []string{id}
		}
	}
	return store.aliasVirtualIDsLocked(id)
}

// browseDigestWriter writes length-prefixed fields into one hash, so adjacent
// fields can never be confused with each other. Fields are staged in a buffer
// and hashed in blocks, which avoids converting every string to a byte slice.
type browseDigestWriter struct {
	h   hash.Hash
	buf []byte
}

const browseDigestFlushBytes = 16 << 10

func (w *browseDigestWriter) count(n int) {
	w.buf = binary.AppendUvarint(w.buf, uint64(n))
	w.flushIfFull()
}

func (w *browseDigestWriter) field(value string) {
	w.buf = binary.AppendUvarint(w.buf, uint64(len(value)))
	w.buf = append(w.buf, value...)
	w.flushIfFull()
}

func (w *browseDigestWriter) flushIfFull() {
	if len(w.buf) >= browseDigestFlushBytes {
		w.h.Write(w.buf)
		w.buf = w.buf[:0]
	}
}

func (w *browseDigestWriter) sum() []byte {
	w.h.Write(w.buf)
	w.buf = w.buf[:0]
	return w.h.Sum(nil)
}

// pairs writes an entry's physical copies in a stable order; an unknown alias
// writes none. Order among additional instances is not meaningful.
func (w *browseDigestWriter) pairs(store *IDStore, entry *idEntry) {
	if entry == nil {
		w.count(0)
		return
	}
	w.count(1 + len(entry.OtherInstances))
	if len(entry.OtherInstances) == 0 {
		w.field(entry.OriginalID)
		w.field(store.serverIDLocked(entry.server))
		return
	}
	pairs := make([]AdditionalInstance, 0, 1+len(entry.OtherInstances))
	pairs = append(pairs, AdditionalInstance{OriginalID: entry.OriginalID, ServerID: store.serverIDLocked(entry.server)})
	pairs = append(pairs, entry.OtherInstances...)
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].OriginalID != pairs[j].OriginalID {
			return pairs[i].OriginalID < pairs[j].OriginalID
		}
		return pairs[i].ServerID < pairs[j].ServerID
	})
	for _, pair := range pairs {
		w.field(pair.OriginalID)
		w.field(pair.ServerID)
	}
}

// browseFamilyDuplicates returns the positions of ids whose alias family
// already appeared earlier in ids (a repeated id counts too), in order. No
// result means the ids are pairwise distinct families.
func (a *App) browseFamilyDuplicates(ids []string) []int {
	if a.IDStore == nil {
		return nil
	}
	store := a.IDStore
	store.mu.RLock()
	defer store.mu.RUnlock()
	var duplicates []int
	seen := make(map[string]bool, len(ids))
	for index, id := range ids {
		if id == "" {
			continue
		}
		family := browseAliasFamilyLocked(store, id)
		if slices.ContainsFunc(family, func(alias string) bool { return seen[alias] }) {
			duplicates = append(duplicates, index)
			continue
		}
		for _, alias := range family {
			seen[alias] = true
		}
	}
	return duplicates
}

// dropBrowseMembers removes the members at the given ascending positions.
func dropBrowseMembers(members []catalogBrowseMember, positions []int) []catalogBrowseMember {
	out := make([]catalogBrowseMember, 0, len(members)-len(positions))
	next := 0
	for index, member := range members {
		if next < len(positions) && positions[next] == index {
			next++
			continue
		}
		out = append(out, member)
	}
	return out
}
