// series_discovery_evidence.go owns the completeness proof of provider-id copy
// discovery (review R6) and the source-range proof the unplayed count consumes
// (review R9). A search is only complete for one explicit scope: the known
// physical family it covered, the content view every family member was read
// under, and the candidate server plus its own content view. A switched upstream
// account or a newly authorized server produces a different scope, so an old
// record can never be reused.
package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const (
	// seriesDiscoveryEvidenceVersion invalidates evidence keys whenever the way
	// a scope is summarized changes.
	seriesDiscoveryEvidenceVersion = "series-discovery-evidence-v1"
	// seriesDiscoveryReasonOK is the reason of a conclusive, complete search.
	seriesDiscoveryReasonOK = "ok"
)

// seriesDiscoveryEvidence is the stored outcome of one candidate-server search
// for one series family scope.
//
// Scope is the digest of everything the conclusion depends on: the family
// members with their content views and the candidate server with its own
// content view. It is also encoded into the cache key. Complete=true is the only
// state a later exact count may consume: either HasCopy is true and
// CopyOriginalID names the linked copy, or HasCopy is false and the server
// provably holds no copy of this family. A record with Complete=false only
// suppresses an immediate retry; Reason says why the search could not finish.
type seriesDiscoveryEvidence struct {
	Scope          string
	Complete       bool
	HasCopy        bool
	CopyOriginalID string
	Reason         string
	CompletedAt    time.Time
}

// seriesDiscoveryFamilyMember is one known physical copy of a series family.
type seriesDiscoveryFamilyMember struct {
	serverID   string
	originalID string
	viewDigest string
}

// seriesDiscoveryFamilyDigest summarizes the family a copy search covered. The
// member identities keep two different families apart; the per-member content
// views stop the proof from surviving an upstream account switch on any known
// copy. The member order never changes the digest.
func seriesDiscoveryFamilyDigest(members []seriesDiscoveryFamilyMember) string {
	sorted := make([]seriesDiscoveryFamilyMember, len(members))
	copy(sorted, members)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].serverID != sorted[j].serverID {
			return sorted[i].serverID < sorted[j].serverID
		}
		if sorted[i].originalID != sorted[j].originalID {
			return sorted[i].originalID < sorted[j].originalID
		}
		return sorted[i].viewDigest < sorted[j].viewDigest
	})
	fields := make([]string, 0, len(sorted)+1)
	fields = append(fields, seriesDiscoveryEvidenceVersion)
	for _, member := range sorted {
		fields = append(fields, member.serverID+"\x00"+member.originalID+"\x00"+member.viewDigest)
	}
	return episodeInventoryDigest(fields)
}

// seriesDiscoveryEvidenceScope binds the family summary to one candidate server
// and its own content view. The same digest is used for the cache key and for
// the stored record, so a lookup can never read a record from another scope.
func seriesDiscoveryEvidenceScope(familyDigest string, peerID, peerViewDigest string) string {
	return episodeInventoryDigest([]string{seriesDiscoveryEvidenceVersion, familyDigest, peerID, peerViewDigest})
}

func seriesDiscoveryEvidenceKey(scope string) string {
	return "discovery-evidence\x00" + scope
}

// seriesIdentityViewDigest is the content view of one upstream for identity
// records: the proxy configuration identity, the client's configured identity,
// the authenticated upstream user and its resident identity. Online state is
// deliberately excluded - a metadata fact does not become wrong because a
// server briefly flopped.
func seriesIdentityViewDigest(app *App, client *UpstreamClient) string {
	if client == nil {
		return ""
	}
	serverID := ""
	if app != nil && app.ConfigStore != nil {
		serverID = app.ConfigStore.Snapshot().Server.ID
	}
	configJSON, _ := json.Marshal(client.ConfigSnapshot())
	sum := sha256.Sum256([]byte(strings.Join([]string{
		seriesIdentityViewDigestVersion,
		serverID,
		client.ID,
		client.authSnapshot().UserID,
		string(configJSON),
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// discoveryFamily summarizes the known copies one search must cover, keeping
// only online servers this request may query. When all family copies are online
// this matches episodeInventorySources's seriesScopeCopies scope, so both sides
// compute the same family digest without letting an offline sibling poison
// discovery with an empty view digest.
func (r *seriesIdentityResolver) discoveryFamily(target *seriesIdentityMember) ([]seriesDiscoveryFamilyMember, []string) {
	copies := appendIfMissing(r.app.IDStore.PhysicalInstances(target.virtualID), AdditionalInstance{OriginalID: target.key.originalID, ServerID: target.key.serverID})
	eligible := make([]AdditionalInstance, 0, len(copies))
	for _, pair := range copies {
		if r.clients[pair.ServerID] != nil {
			eligible = append(eligible, pair)
		}
	}
	if len(eligible) == 0 && r.app.episodeInventoryServerUsable(r.reqCtx, target.key.serverID) {
		eligible = append(eligible, AdditionalInstance{OriginalID: target.key.originalID, ServerID: target.key.serverID})
	}
	scoped := r.app.selectHealthyCopies(eligible, r.now)
	members := make([]seriesDiscoveryFamilyMember, 0, len(scoped))
	servers := make([]string, 0, len(scoped))
	for _, pair := range scoped {
		members = append(members, seriesDiscoveryFamilyMember{
			serverID: pair.ServerID, originalID: pair.OriginalID, viewDigest: r.targetViewDigest(pair.ServerID),
		})
		servers = append(servers, pair.ServerID)
	}
	return members, servers
}

// discoveryPeers returns every allowed server that is not already a known copy.
func (r *seriesIdentityResolver) discoveryPeers(familyServers []string) []*UpstreamClient {
	inFamily := make(map[string]bool, len(familyServers))
	for _, serverID := range familyServers {
		inFamily[serverID] = true
	}
	peers := make([]*UpstreamClient, 0, len(r.clients))
	for id, client := range r.clients {
		if inFamily[id] || client == nil {
			continue
		}
		peers = append(peers, client)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].ID < peers[j].ID })
	return peers
}

// discoveryFamilyFacts returns the identity facts of every known copy in the
// active scope together with one in-scope anchor member (preferring target when
// it is in scope) for linking newly discovered copies. Resolving all missing
// members in one batch avoids extra round-trips and lets discovery proceed when
// target was demoted even if the first remaining sibling cannot be fetched.
func (r *seriesIdentityResolver) discoveryFamilyFacts(target *seriesIdentityMember, family []seriesDiscoveryFamilyMember) ([]dedupFacts, *seriesIdentityMember, bool) {
	var facts []dedupFacts
	var anchor *seriesIdentityMember
	missing := make([]seriesIdentityKey, 0, len(family))
	seen := make(map[seriesIdentityKey]bool, len(family))
	for _, member := range family {
		if member.serverID == target.key.serverID && member.originalID == target.key.originalID {
			facts = append(facts, target.facts)
			seen[target.key] = true
			anchor = target
			break
		}
	}
	for _, member := range family {
		key := seriesIdentityKey{serverID: member.serverID, originalID: member.originalID}
		if seen[key] {
			continue
		}
		seen[key] = true
		if known, ok := r.knownFacts[key]; ok {
			facts = append(facts, known)
			if anchor == nil {
				anchor = &seriesIdentityMember{key: key, virtualID: target.virtualID, facts: known}
			}
			continue
		}
		missing = append(missing, key)
	}
	if len(missing) == 0 {
		return facts, anchor, anchor != nil
	}
	resolved, complete := r.resolveParentFacts(missing, nil)
	for _, key := range missing {
		if value, ok := resolved[key]; ok {
			facts = append(facts, value)
			r.knownFacts[key] = value
			if anchor == nil {
				anchor = &seriesIdentityMember{key: key, virtualID: target.virtualID, facts: value}
			}
		}
	}
	return facts, anchor, complete && anchor != nil
}

// discoveryProviderTerms unions the provider terms of every family member.
func discoveryProviderTerms(facts []dedupFacts) []string {
	seen := map[string]struct{}{}
	for _, fact := range facts {
		for _, term := range providerTerms(fact.providers) {
			seen[term] = struct{}{}
		}
	}
	terms := make([]string, 0, len(seen))
	for term := range seen {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	return terms
}

// discoveryEvidence reads the stored outcome of one peer search for a family.
func (r *seriesIdentityResolver) discoveryEvidence(familyDigest string, peer *UpstreamClient) (seriesDiscoveryEvidence, bool) {
	if r.app == nil || peer == nil {
		return seriesDiscoveryEvidence{}, false
	}
	scope := seriesDiscoveryEvidenceScope(familyDigest, peer.ID, r.viewDigest(peer))
	return r.app.seriesMetadata.lookupDiscovery(seriesDiscoveryEvidenceKey(scope), r.now)
}

// storeDiscoveryEvidence keeps one scoped peer conclusion. The scope digest is
// recomputed here, so a record can never be stored under a family or peer it
// does not describe.
func (r *seriesIdentityResolver) storeDiscoveryEvidence(familyDigest string, peer *UpstreamClient, evidence seriesDiscoveryEvidence) {
	if r.app == nil || peer == nil {
		return
	}
	evidence.Scope = seriesDiscoveryEvidenceScope(familyDigest, peer.ID, r.viewDigest(peer))
	evidence.CompletedAt = r.now
	if evidence.Reason == "" {
		evidence.Reason = seriesDiscoveryReasonOK
	}
	r.app.seriesMetadata.storeDiscovery(seriesDiscoveryEvidenceKey(evidence.Scope), evidence, r.now)
}

// storeIncompleteDiscoveryEvidence records an unfinished search for the given
// peers. Complete negative evidence is never downgraded by a later failure.
func (r *seriesIdentityResolver) storeIncompleteDiscoveryEvidence(familyDigest string, peers []*UpstreamClient, reason string) {
	for _, peer := range peers {
		if evidence, found := r.discoveryEvidence(familyDigest, peer); found && evidence.Complete && !evidence.HasCopy {
			continue
		}
		r.storeDiscoveryEvidence(familyDigest, peer, seriesDiscoveryEvidence{Reason: reason})
	}
}

// noteDiscoveryIncomplete carries a stored failure reason into this
// resolution's completeness result, so an unconclusive search is never
// reported as complete.
func (r *seriesIdentityResolver) noteDiscoveryIncomplete(reason string) {
	r.discoveryIncomplete = true
	switch reason {
	case seriesResolutionReasonBudget:
		r.budgetExhausted = true
	case seriesResolutionReasonUpstream:
		r.upstreamFailed = true
	case seriesResolutionReasonTruncated:
		r.truncated = true
	case seriesResolutionReasonNoProviders:
		r.noProviders = true
	}
}

// lookupSeriesDiscoveryEvidence reads the evidence record of one candidate
// server for one family scope. A missing or expired record reports false; the
// caller must then treat the range as unproven.
func (a *App) lookupSeriesDiscoveryEvidence(familyDigest string, peer *UpstreamClient, now time.Time) (seriesDiscoveryEvidence, bool) {
	if a == nil || peer == nil {
		return seriesDiscoveryEvidence{}, false
	}
	scope := seriesDiscoveryEvidenceScope(familyDigest, peer.ID, seriesIdentityViewDigest(a, peer))
	return a.seriesMetadata.lookupDiscovery(seriesDiscoveryEvidenceKey(scope), now)
}

// prefetchSeriesDiscovery asks the series identity resolver for one bounded copy
// search of this family (review R9). It never makes the current count exact: a
// newly linked copy has no inventory yet, so the caller still answers unknown
// and a later request reads the stored evidence.
func (a *App) prefetchSeriesDiscovery(ctx context.Context, reqCtx *RequestContext, targetVirtualID string, kind episodeCountKind, sources []episodeInventorySource) {
	if a == nil || a.IDStore == nil || len(sources) == 0 {
		return
	}
	seriesVirtualID := targetVirtualID
	if kind == episodeCountSeason {
		// The discovered scope is the parent series family, never the season id.
		seriesVirtualID = a.IDStore.GetOrCreateVirtualID(sources[0].key.SeriesOriginalID, sources[0].key.ServerID)
	}
	if strings.TrimSpace(seriesVirtualID) == "" {
		return
	}
	a.ensureSeriesRouteIdentity(ctx, reqCtx, seriesVirtualID, requestCatalogBudget(reqCtx))
}
