package backend

import "encoding/json"

// adminUpstreamPanelEcho is the read-only part of the upstream list DTO that the
// management panel loads and echoes back when the operator saves the edit form
// (review AT-10, COMPLETION-REVIEW §3).
//
// The panel's server list rows carry configuration together with runtime state —
// login-retry backoff, resident-UA metadata and the viewing-activity summary. The
// panel cannot apply that state, so the edit body is not a second write API for
// it; these fields are deliberately accepted and ignored. The strict admin-write
// decoder still rejects every genuinely unknown field, and every real
// configuration field keeps its own write field in adminUpstreamInput, so this
// echo cannot silently swallow an edit.
//
// Keep the tags in sync with handleAdminUpstreamList. None of them is applied:
// aggregationEnabled has its own PATCH endpoint, id/index only identify the row
// (the request path names the target) and online is derived from the live client.
type adminUpstreamPanelEcho struct {
	// Older panels echoed the row's aggregation switch with the edit form; the
	// dedicated PATCH endpoint stays authoritative (see commit 7ddeb39).
	AggregationEnabled *bool   `json:"aggregationEnabled"`
	ID                 *string `json:"id"`
	Index              *int    `json:"index"`
	Online             *bool   `json:"online"`

	// Login retry backoff: category and next-attempt time, never credentials.
	LoginRetryFailures json.RawMessage `json:"loginRetryFailures"`
	LoginRetryFailure  json.RawMessage `json:"loginRetryFailure"`
	LoginRetryNextAt   json.RawMessage `json:"loginRetryNextAt"`

	// Resident-UA binding metadata read from the UA library.
	UAProfileName        *string `json:"uaProfileName"`
	UAProfileRevision    *uint64 `json:"uaProfileRevision"`
	UAIdentityVersion    *uint64 `json:"uaIdentityVersion"`
	UAIsOld              *bool   `json:"uaIsOld"`
	UAAgeKnown           *bool   `json:"uaAgeKnown"`
	UAIdentityCapturedAt *string `json:"uaIdentityCapturedAt"`
	UABindingMissing     *bool   `json:"uaBindingMissing"`
	UALibraryUnavailable *bool   `json:"uaLibraryUnavailable"`

	// Viewing-activity summary for the node (K4), maintained by its own endpoint.
	Activity json.RawMessage `json:"activity"`
}
