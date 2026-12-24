package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// metadataLookup shares the caller's limits across the original request,
// alternate route and sequential details. Each attempt releases its slot
// before any further lookup (including parental inheritance).
type metadataLookup struct {
	app        *App
	reqCtx     *RequestContext
	client     *UpstreamClient
	session    *parentalReadSession
	takeBudget func() bool
}

var errMetadataBudget = errors.New("metadata request budget exhausted")

func (m metadataLookup) get(ctx context.Context, path string, query url.Values) (any, error) {
	select {
	case m.session.slots <- struct{}{}:
		defer func() { <-m.session.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.takeBudget == nil || !m.takeBudget() {
		return nil, errMetadataBudget
	}
	if query.Has("Ids") {
		return m.client.getListJSON(ctx, m.reqCtx, m.app.Identity, path, query)
	}
	return m.client.RequestJSON(ctx, m.reqCtx, m.app.Identity, http.MethodGet, path, query, nil)
}

func (m metadataLookup) userPath() (string, bool) {
	uid := strings.TrimSpace(m.client.clientUserID())
	if uid == "" {
		return "", false
	}
	return "/Users/" + url.PathEscape(uid) + "/Items", true
}

func isMetadataBatchFallbackStatus(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusRequestURITooLong,
		http.StatusUnprocessableEntity,
		http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func canFallbackMetadataBatch(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, errMetadataBudget) {
		return false
	}
	if _, preparation := asPreparationError(err); preparation {
		return false
	}
	resp, ok := asUpstreamResponseError(err)
	return ok && isMetadataBatchFallbackStatus(resp.StatusCode)
}

func canContinueMetadataDetails(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, errMetadataBudget) {
		return false
	}
	if _, preparation := asPreparationError(err); preparation {
		return false
	}
	resp, ok := asUpstreamResponseError(err)
	if !ok {
		return false
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

func (m metadataLookup) batch(ctx context.Context, path string, query url.Values) (any, error) {
	payload, err := m.get(ctx, path, query)
	if path == "/Items" && canFallbackMetadataBatch(ctx, err) {
		if userPath, ok := m.userPath(); ok {
			return m.get(ctx, userPath, query)
		}
	}
	return payload, err
}

func metadataQuery(client *UpstreamClient, ids []string, fields string) url.Values {
	return url.Values{"Ids": {strings.Join(ids, ",")}, "UserId": {client.clientUserID()}, "Fields": {fields}}
}

// Only a failed batch justifies individual reads. A successful batch can
// legitimately omit deleted, inaccessible or filtered items. Preserve its
// envelope so the local filter can still verify TotalRecordCount.
func (m metadataLookup) items(ctx context.Context, path string, query url.Values, ids []string) (payload any, incomplete bool) {
	payload, err := m.batch(ctx, path, query)
	if err == nil {
		return payload, false
	}
	if !canFallbackMetadataBatch(ctx, err) {
		return nil, true
	}
	return m.details(ctx, query, ids)
}

func (m metadataLookup) details(ctx context.Context, query url.Values, ids []string) (payload any, incomplete bool) {
	userPath, ok := m.userPath()
	if !ok {
		return nil, true
	}

	detailQuery := url.Values{}
	for _, key := range []string{"Fields", "EnableImages", "EnableImageTypes", "ImageTypeLimit", "EnableUserData"} {
		if k := queryKey(query, key); k != "" && len(query[k]) > 0 {
			detailQuery[key] = query[k]
		}
	}
	var rows []any
	for _, id := range ids {
		if ctx.Err() != nil {
			if len(rows) == 0 {
				return nil, true
			}
			return rows, true
		}
		raw, err := m.get(ctx, userPath+"/"+url.PathEscape(id), detailQuery)
		if err != nil && !canContinueMetadataDetails(ctx, err) {
			if len(rows) == 0 {
				return nil, true
			}
			return rows, true
		}
		item, _ := raw.(map[string]any)
		if err != nil || id == "" || itemID(item) != id {
			// Even a missing detail cannot invalidate confirmed siblings.
			incomplete = true
			continue
		}
		match, known := metadataDetailMatches(item, query)
		if !known {
			incomplete = true
			continue
		}
		if match {
			rows = append(rows, item)
		}
	}
	if len(rows) == 0 {
		return nil, incomplete
	}
	return rows, incomplete
}

// Detail endpoints do not enforce directory predicates. Only admit a row
// when its DTO proves membership. Never silently broaden a search, taxonomy
// filter or recursive scope that would require additional upstream facts.
func metadataDetailMatches(item map[string]any, query url.Values) (match, known bool) {
	match, known = parseMetadataTypeFilters(query).matches(item)
	if known && !match {
		return false, true
	}
	unknown := !known
	for key, values := range query {
		switch strings.ToLower(key) {
		case "ids", "userid", "fields", "startindex", "limit", "sortby", "sortorder", "randomseed", "recursive",
			"enableimages", "enableimagetypes", "imagetypelimit", "enableuserdata", "enabletotalrecordcount",
			"api_key", "apikey", "x-emby-token", "x-mediabrowser-token",
			"x-emby-client", "x-emby-client-version", "x-emby-device-id", "x-emby-device-name", "x-emby-language",
			"deviceid", "reqformat":
		case "parentid":
			parent := ""
			ambiguous := false
			for _, v := range values {
				trimmed := strings.TrimSpace(v)
				if trimmed == "" {
					continue
				}
				if parent != "" && parent != trimmed {
					ambiguous = true
					break
				}
				parent = trimmed
			}
			if ambiguous {
				unknown = true
				continue
			}
			if parent == "" || parent == "0" || strings.EqualFold(parent, "root") || itemText(item, "ParentId") == parent {
				continue
			}
			if catalogQueryRecursive(query) {
				if itemText(item, "TopParentId") == parent || itemText(item, "SeriesId") == parent || itemText(item, "SeasonId") == parent {
					continue
				}
				unknown = true
				continue
			}
			if itemText(item, "ParentId") != "" {
				return false, true
			}
			unknown = true
		case "includeitemtypes", "excludeitemtypes", "mediatypes":
			// Already checked against the DTO above.
		default:
			unknown = true
		}
	}
	if unknown {
		return false, false
	}
	return true, true
}

// Both ID batches and individual details can bypass upstream type filters.
// Combine repeated values and differently cased spellings of the same key.
type metadataTypeFilters struct {
	include []string
	exclude []string
	media   []string
}

func parseMetadataTypeFilters(query url.Values) metadataTypeFilters {
	var filters metadataTypeFilters
	for key, values := range query {
		var dst *[]string
		switch strings.ToLower(key) {
		case "includeitemtypes":
			dst = &filters.include
		case "excludeitemtypes":
			dst = &filters.exclude
		case "mediatypes":
			dst = &filters.media
		default:
			continue
		}
		for _, raw := range values {
			if parts := splitQueryList(raw); len(parts) > 0 {
				*dst = append(*dst, parts...)
			}
		}
	}
	return filters
}

func metadataValueInList(value string, candidates []string) bool {
	for _, candidate := range candidates {
		if strings.EqualFold(candidate, value) {
			return true
		}
	}
	return false
}

func (filters metadataTypeFilters) matches(item map[string]any) (match, known bool) {
	if len(filters.include) == 0 && len(filters.exclude) == 0 && len(filters.media) == 0 {
		return true, true
	}
	unknown := false
	if len(filters.include) > 0 || len(filters.exclude) > 0 {
		itemType := strings.TrimSpace(itemText(item, "Type"))
		if itemType == "" {
			unknown = true
		} else {
			if len(filters.include) > 0 && !metadataValueInList(itemType, filters.include) {
				return false, true
			}
			if len(filters.exclude) > 0 && metadataValueInList(itemType, filters.exclude) {
				return false, true
			}
		}
	}
	if len(filters.media) > 0 {
		mediaType := strings.TrimSpace(itemText(item, "MediaType"))
		if mediaType == "" {
			unknown = true
		} else if !metadataValueInList(mediaType, filters.media) {
			return false, true
		}
	}
	return !unknown, !unknown
}
