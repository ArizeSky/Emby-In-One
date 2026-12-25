package backend

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	imageTypePattern  = regexp.MustCompile(`^[A-Za-z]+$`)
	imageIndexPattern = regexp.MustCompile(`^[0-9]+$`)
	pathEscapeByte    = regexp.MustCompile(`%[0-9a-fA-F]{2}`)
)

func validImagePath(r *http.Request) bool {
	index := r.PathValue("imageIndex")
	return imageTypePattern.MatchString(r.PathValue("imageType")) && (index == "" || imageIndexPattern.MatchString(index))
}

// Inspect further decoding without changing the path sent on the wire. A
// literal percent may coexist with valid escapes, so decode each triplet
// independently. Bound nested encodings to avoid quadratic work.
func safeDecodedPath(path string, streamRest bool) bool {
	for depth := 0; depth < 4; depth++ {
		if strings.ContainsRune(path, '\\') || strings.IndexFunc(path, unicode.IsControl) >= 0 || streamRest && strings.ContainsAny(path, "?#") {
			return false
		}
		for segment := range strings.SplitSeq(path, "/") {
			if segment == "." || segment == ".." || streamRest && segment == "" {
				return false
			}
		}
		if !strings.Contains(path, "%") || !pathEscapeByte.MatchString(path) {
			return true
		}
		path = pathEscapeByte.ReplaceAllStringFunc(path, func(s string) string {
			decoded, _ := url.PathUnescape(s)
			return decoded
		})
	}
	return false
}

func escapeStreamRest(rest string) string {
	parts := strings.Split(rest, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func parseUpstreamURL(base, path string) (*url.URL, error) {
	target, err := url.Parse(base + path)
	if err != nil {
		return nil, newClientInputPreparationError("unparsable-url", "path")
	}
	if !safeDecodedPath(target.Path, false) {
		return nil, newClientInputPreparationError("invalid-path", "path")
	}
	return target, nil
}
