package posthogmcp

import (
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// clientCapabilitiesMetaKey is the request _meta key where MCP revision
// 2026-07-28 has a client declare its capabilities on every request.
const clientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"

const (
	maxCapabilityTokenRunes = 128
	maxCapabilityTokens     = 32
)

// clientCapabilityTokens returns the capabilities the request's _meta
// declares, as $mcp_client_capabilities records them, or nil when the key is
// missing or its value is not a JSON object. An object that declares nothing
// gives an empty, non-nil slice, which is sent as [].
//
// Tokens come from keys, never from values: each top-level key whose value is
// an object, and <key>.<child> for each key of such an object whose own value
// is an object. Nothing deeper is read. An empty top-level elicitation object
// also declares elicitation.form, since the revision reads it as form mode.
// Tokens longer than maxCapabilityTokenRunes code points are left out; the
// rest are sorted by code point, deduplicated, and the first
// maxCapabilityTokens are kept.
//
// meta is the request's _meta as the client sent it, decoded from JSON, so an
// object is a map[string]any.
func clientCapabilityTokens(meta map[string]any) []string {
	capabilities, ok := meta[clientCapabilitiesMetaKey].(map[string]any)
	if !ok {
		return nil
	}
	tokens := smallestTokens{kept: make([]string, 0, maxCapabilityTokens+1)}
	for key, value := range capabilities {
		children, ok := value.(map[string]any)
		if key == "" || !ok {
			continue
		}
		if key == "elicitation" && len(children) == 0 {
			tokens.keep("elicitation", "form")
		}
		// Lengths are checked before a token is built: a long key repeated in
		// every child token would cost far more memory than the request. A key
		// too long to be a token has no child short enough either.
		keyRunes := utf8.RuneCountInString(key)
		if keyRunes > maxCapabilityTokenRunes {
			continue
		}
		tokens.keep(key, "")
		room := maxCapabilityTokenRunes - keyRunes - 1
		for child, grandchildren := range children {
			if _, ok := grandchildren.(map[string]any); !ok || child == "" || utf8.RuneCountInString(child) > room {
				continue
			}
			tokens.keep(key, child)
		}
	}
	return tokens.kept
}

// smallestTokens keeps the first maxCapabilityTokens distinct tokens in code
// point order, sorted, as candidates arrive. A candidate is compared in place
// and built only when it is kept, so a declaration of many keys allocates and
// retains no more than the tokens sent.
//
// Byte order is code point order for UTF-8, and decoded JSON is valid UTF-8:
// the decoder turns invalid bytes and lone surrogates into U+FFFD.
type smallestTokens struct {
	kept []string
}

// keep offers the token key, or key.child when child is not empty.
func (s *smallestTokens) keep(key, child string) {
	full := len(s.kept) == maxCapabilityTokens
	if full && compareToken(key, child, s.kept[maxCapabilityTokens-1]) >= 0 {
		return
	}
	at, found := sort.Find(len(s.kept), func(i int) int { return compareToken(key, child, s.kept[i]) })
	if found {
		return
	}
	token := key
	if child != "" {
		token = key + "." + child
	}
	s.kept = slices.Insert(s.kept, at, token)
	if full {
		s.kept[maxCapabilityTokens] = ""
		s.kept = s.kept[:maxCapabilityTokens]
	}
}

// compareToken compares the token key, or key.child when child is not empty,
// with token, byte by byte, without building it.
func compareToken(key, child, token string) int {
	if !strings.HasPrefix(token, key) {
		return strings.Compare(key, token)
	}
	rest := token[len(key):]
	switch {
	case child == "" && rest == "":
		return 0
	case child == "":
		return -1
	case rest == "":
		return 1
	case rest[0] != '.':
		return strings.Compare(".", rest[:1])
	}
	return strings.Compare(child, rest[1:])
}
