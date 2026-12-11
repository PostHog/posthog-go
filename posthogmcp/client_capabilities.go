package posthogmcp

import (
	"sort"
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
// Tokens longer than 128 code points are left out; the rest are sorted by code
// point, deduplicated, and the first 32 are kept.
//
// meta is the request's _meta as the client sent it, decoded from JSON, so an
// object is a map[string]any.
func clientCapabilityTokens(meta map[string]any) []string {
	capabilities, ok := meta[clientCapabilitiesMetaKey].(map[string]any)
	if !ok {
		return nil
	}
	seen := make(map[string]struct{})
	for key, value := range capabilities {
		children, ok := value.(map[string]any)
		if key == "" || !ok {
			continue
		}
		if key == "elicitation" && len(children) == 0 {
			seen["elicitation.form"] = struct{}{}
		}
		// Lengths are checked before a token is built: a long key repeated in
		// every child token would cost far more memory than the request. A key
		// too long to be a token has no child short enough either.
		keyRunes := utf8.RuneCountInString(key)
		if keyRunes > maxCapabilityTokenRunes {
			continue
		}
		seen[key] = struct{}{}
		room := maxCapabilityTokenRunes - keyRunes - 1
		for child, grandchildren := range children {
			if _, ok := grandchildren.(map[string]any); !ok || child == "" || utf8.RuneCountInString(child) > room {
				continue
			}
			seen[key+"."+child] = struct{}{}
		}
	}
	tokens := make([]string, 0, len(seen))
	for token := range seen {
		tokens = append(tokens, token)
	}
	// Byte order is code point order for UTF-8, and decoded JSON is valid
	// UTF-8: the decoder turns invalid bytes and lone surrogates into U+FFFD.
	sort.Strings(tokens)
	if len(tokens) > maxCapabilityTokens {
		tokens = tokens[:maxCapabilityTokens:maxCapabilityTokens]
	}
	return tokens
}
