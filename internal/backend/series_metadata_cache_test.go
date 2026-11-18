package backend

import (
	"testing"
	"time"
)

// TestSeriesDiscoveryEvidenceTTLFollowsCompleteness pins the three lifetimes of
// a copy-search record (review R6): a linked-copy proof is kept for a normal
// page lifetime, an absence proof is rechecked sooner, and an inconclusive
// attempt only suppresses an immediate retry.
func TestSeriesDiscoveryEvidenceTTLFollowsCompleteness(t *testing.T) {
	var cache seriesMetadataCache
	now := time.Now()
	linkedKey := seriesDiscoveryEvidenceKey("scope-linked")
	cache.storeDiscovery(linkedKey, seriesDiscoveryEvidence{
		Scope:          "scope-linked",
		Complete:       true,
		HasCopy:        true,
		CopyOriginalID: "series-b",
		Reason:         seriesDiscoveryReasonOK,
		CompletedAt:    now,
	}, now)
	if evidence, ok := cache.lookupDiscovery(linkedKey, now.Add(9*time.Minute)); !ok || !evidence.Complete || !evidence.HasCopy {
		t.Fatalf("linked-copy evidence missing inside its TTL: ok=%v evidence=%+v", ok, evidence)
	}
	if _, ok := cache.lookupDiscovery(linkedKey, now.Add(11*time.Minute)); ok {
		t.Fatal("linked-copy evidence outlived the ten minute TTL")
	}

	absenceKey := seriesDiscoveryEvidenceKey("scope-absence")
	cache.storeDiscovery(absenceKey, seriesDiscoveryEvidence{
		Scope:       "scope-absence",
		Complete:    true,
		Reason:      seriesDiscoveryReasonOK,
		CompletedAt: now,
	}, now)
	if _, ok := cache.lookupDiscovery(absenceKey, now.Add(4*time.Minute)); !ok {
		t.Fatal("absence evidence expired before its shorter TTL")
	}
	if _, ok := cache.lookupDiscovery(absenceKey, now.Add(6*time.Minute)); ok {
		t.Fatal("absence evidence outlived its shorter TTL")
	}

	incompleteKey := seriesDiscoveryEvidenceKey("scope-incomplete")
	cache.storeDiscovery(incompleteKey, seriesDiscoveryEvidence{
		Scope:       "scope-incomplete",
		Reason:      seriesResolutionReasonUpstream,
		CompletedAt: now,
	}, now)
	if evidence, ok := cache.lookupDiscovery(incompleteKey, now.Add(29*time.Second)); !ok || evidence.Complete || evidence.Reason != "upstream" {
		t.Fatalf("incomplete evidence not readable inside its retry window: ok=%v evidence=%+v", ok, evidence)
	}
	if _, ok := cache.lookupDiscovery(incompleteKey, now.Add(31*time.Second)); ok {
		t.Fatal("incomplete evidence outlived the retry TTL")
	}
}

// TestSeriesDiscoveryEvidenceScopeSeparatesViewAndPeer proves the scope keeps
// the two invalidation cases the review requires apart: a switched upstream
// account and a newly authorized server never reuse an old proof.
func TestSeriesDiscoveryEvidenceScopeSeparatesViewAndPeer(t *testing.T) {
	family := seriesDiscoveryFamilyDigest([]seriesDiscoveryFamilyMember{{
		serverID:   "server-a",
		originalID: "series-1",
		viewDigest: "view-a",
	}})
	baseline := seriesDiscoveryEvidenceScope(family, "server-b", "view-b")
	if baseline == "" {
		t.Fatal("discovery scope digest is empty")
	}
	if other := seriesDiscoveryEvidenceScope(family, "server-b", "view-b-other"); other == baseline {
		t.Fatal("a switched upstream account reused the discovery scope")
	}
	if other := seriesDiscoveryEvidenceScope(family, "server-c", "view-b"); other == baseline {
		t.Fatal("a newly authorized server reused the discovery scope")
	}
	switchedFamily := seriesDiscoveryFamilyDigest([]seriesDiscoveryFamilyMember{{
		serverID:   "server-a",
		originalID: "series-1",
		viewDigest: "view-a-other",
	}})
	if other := seriesDiscoveryEvidenceScope(switchedFamily, "server-b", "view-b"); other == baseline {
		t.Fatal("a switched family account reused the discovery scope")
	}
}
