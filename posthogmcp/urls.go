package posthogmcp

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// A port of posthog-python's _sanitize_urls: redact URL userinfo and the
// values of credential-bearing query and fragment fields, returning any URL
// with nothing to redact byte-for-byte. A URL nested in a field value stays
// only when it is plain (see sanitizeNestedURLValue).

// Python's `\s` on str, which is wider than RE2's ASCII `\s`.
const pythonWhitespace = `\t\n\v\f\r \x1c-\x1f\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

const (
	urlSchemePattern = `[a-z][a-z0-9+.-]{0,63}`
	urlBodyCharacter = `[^` + pythonWhitespace + `<>"]`

	absoluteURLPattern = urlSchemePattern + `:` + urlBodyCharacter + `+`
	// A relative reference has no scheme to find it by. A scheme-relative one
	// opens with a non-empty authority, which can carry user info. A
	// path-relative one (`/cb?code=x`, `./cb#token=x`) is matched from its `?`
	// or `#`: the path in front is never rewritten, and a bare path has nothing
	// to redact.
	schemeRelativeURLPattern = `//[^` + pythonWhitespace + `<>"/?#]` + urlBodyCharacter + `*`
	urlFieldsPattern         = `[?#]` + urlBodyCharacter + `+`
	// Where an authority opens, with or without a scheme in front.
	urlAuthorityOpeningPattern = `(?i)(?:` + urlSchemePattern + `:)?//`
	anyURLPattern              = `(?i)(?:` + absoluteURLPattern + `|` + schemeRelativeURLPattern + `|` + urlFieldsPattern + `)`

	// Split off a URL found in prose and re-appended, so the sentence keeps
	// its punctuation. `'` is in the URL body but closes a quote at its end.
	urlTrailingPunctuation = ".,;:!?)]}'"

	encodedRedactedValue = "%5Bredacted%5D"
	maxURLLength         = 8192
	maxURLQueryFields    = 128
)

var (
	// No leading `\b`, so `resource_https://user:pw@host` still matches. An
	// absolute URL's authority is optional because an MCP resource uri need not
	// have one.
	urlPattern      = regexp.MustCompile(anyURLPattern)
	wholeURLPattern = regexp.MustCompile(`^` + anyURLPattern + `$`)

	// The length bound caps parsing work on an attacker-shaped authority, so it
	// only applies to a match that opens with one: a long data uri must pass.
	urlAuthorityPrefix  = regexp.MustCompile(`^` + urlAuthorityOpeningPattern)
	urlAuthorityOpening = regexp.MustCompile(urlAuthorityOpeningPattern)
	urlAuthorityEnd     = regexp.MustCompile(`[/?#` + pythonWhitespace + `<>"]`)

	// A query key is sensitive when any delimited segment names a credential
	// (`private_token`, `X-Amz-Security-Token`). The `\n?$` ends mirror
	// Python's `$`, which also matches before a trailing newline.
	sensitiveQuerySegmentPattern = regexp.MustCompile(`(?i)(?:^|[-_./;])(?:auth|token|secret|password|passwd|pwd|credential|signature|sig|key|hmac|sas|bearer|jwt|session|sessionid)(?:[-_./;]|\n?$)`)
	// Matched whole: `code` as a segment would eat `country_code`.
	sensitiveQueryKeyPattern = regexp.MustCompile(`(?i)^(?:code|AWSAccessKeyId|GoogleAccessId|Policy)\n?$`)
)

// A key that is an address with a query or fragment of its own
// (`//x.test/cb?token`, `file:/guide#token`), or that runs legacy `;` fields
// together (`download;code`), names the field after its last `?`, `#` or `;`.
func shouldRedactQueryKey(key string) bool {
	for _, delimiter := range []byte{'?', '#', ';'} {
		if i := strings.LastIndexByte(key, delimiter); i >= 0 && namesACredentialKey(key[i+1:]) {
			return true
		}
	}
	return namesACredentialKey(key)
}

func namesACredentialKey(key string) bool {
	return sensitiveKeyPattern.MatchString(key) ||
		sensitiveQuerySegmentPattern.MatchString(key) ||
		sensitiveQueryKeyPattern.MatchString(key)
}

func sanitizeURLs(text string, nested bool) string {
	// A string that is one URL has no prose around it, so its tail belongs to
	// the URL: `?password=hunter2!!!` ends in the password itself.
	if wholeURLPattern.MatchString(text) {
		return sanitizeURL(text, nested, false)
	}
	return urlPattern.ReplaceAllStringFunc(text, func(match string) string {
		return sanitizeURL(match, nested, true)
	})
}

func sanitizeURL(value string, nested, inProse bool) string {
	var b strings.Builder
	for _, piece := range splitAddresses(value) {
		if piece.inFields {
			b.WriteString(sanitizeAddressInFields(piece.text, inProse))
			continue
		}
		b.WriteString(sanitizeSingleURL(piece.text, nested, inProse))
	}
	return b.String()
}

// splitAddresses cuts a match into the addresses it runs together (`URL:https://...`,
// `/doc,https://...`), so a second address cannot hide in the first one's path.
// An address cut off outside any fields is read on its own terms. One cut off
// inside another address's fields sits in that address's query, so it is
// judged as a nested URL: kept only when plain.
func splitAddresses(value string) []address {
	pieces := []address{}
	inFields := false
	for {
		next, nextInFields := nextAddress(value)
		if next < 0 {
			return append(pieces, address{text: value, inFields: inFields})
		}
		pieces = append(pieces, address{text: value[:next], inFields: inFields})
		// Once inside the first address's fields, every later address is too.
		value, inFields = value[next:], inFields || nextInFields
	}
}

type address struct {
	text     string
	inFields bool
}

// nextAddress reports where a second address starts in value, or -1, and
// whether it starts inside value's fields. An address
// in a field's value stays with that field: the field pass judges it there,
// and splitting it off would publish the value's tail. A bare `//` in the fields
// region stays with its field too: split off, it would read the fields after it
// as its authority. Whether an address sits in a value turns on the last
// structural character before it. It walks forward only as far as the address it
// returns, so cutting a match into many addresses stays linear.
func nextAddress(value string) (int, bool) {
	query, fragment, fragmentTail := -1, -1, -1
	var structural byte
	scanned, searchFrom := 0, 0
	for {
		loc := urlAuthorityOpening.FindStringIndex(value[searchFrom:])
		if loc == nil {
			return -1, false
		}
		start := searchFrom + loc[0]
		for ; scanned < start; scanned++ {
			switch c := value[scanned]; {
			case c == '#' && fragment < 0:
				fragment = scanned
				structural = c
			case c == '?' && fragment < 0 && query < 0:
				query = scanned
				structural = c
			// The fragment's own `?` divides it only when no value is open.
			case c == '?' && fragment >= 0 && fragmentTail < 0:
				fragmentTail = scanned
				if structural != '=' {
					structural = c
				}
			case c == '=' || c == '&':
				structural = c
			}
		}
		inFields := query >= 0 || fragment >= 0
		bare := value[start] == '/'
		if start > 0 && (!inFields || (!bare && structural != '=')) {
			return start, inFields
		}
		searchFrom += loc[1]
	}
}

// sanitizeAddressInFields keeps an address cut off inside another address's
// fields only when it is plain. Prose punctuation after it stays unless a
// field in it is open, since then the punctuation may be the value's tail.
func sanitizeAddressInFields(value string, inProse bool) string {
	text := value
	if inProse {
		text = strings.TrimRight(value, urlTrailingPunctuation)
	}
	if sanitizeNestedURLValue(text) == text {
		return value
	}
	if strings.Contains(text, "=") {
		return redactedValue
	}
	return redactedValue + value[len(text):]
}

func sanitizeSingleURL(value string, nested, inProse bool) string {
	if utf8.RuneCountInString(value) > maxURLLength && urlAuthorityPrefix.MatchString(value) {
		return redactedValue
	}
	text := value
	if inProse {
		text = strings.TrimRight(value, urlTrailingPunctuation)
	}
	suffix := value[len(text):]

	rewritten, changed, endsInCredential, err := rewriteURL(text, nested)
	switch {
	case err != nil:
		return redactedValue + suffix
	case !changed:
		return value
	case endsInCredential:
		// The split-off punctuation may be the credential's own tail.
		return rewritten
	default:
		return rewritten + suffix
	}
}

func rewriteURL(text string, nested bool) (rewritten string, changed, endsInCredential bool, err error) {
	u, err := urlsplit(text)
	if err != nil {
		return "", false, false, err
	}
	query, err := parseQSL(u.query, maxURLQueryFields)
	if err != nil {
		return "", false, false, err
	}
	sanitizedQuery := sanitizeURLFields(query, nested)

	// A `?` inside a fragment splits it into two halves judged on their own:
	// `#/callback?token=x` is text then fields, `#a=1?b=2` is fields twice.
	head, tail, hasTail := strings.Cut(u.fragment, "?")
	sanitizedHead, headRewroteLast, err := sanitizeFragmentPart(head, nested)
	if err != nil {
		return "", false, false, err
	}
	sanitizedTail, tailRewroteLast := redactedValue, true
	// A `?` can fall inside a credential (`#password=pre?fix`), so when the head
	// ends in a redacted value the tail goes too.
	if !headRewroteLast || tail == "" {
		sanitizedTail, tailRewroteLast, err = sanitizeFragmentPart(tail, nested)
		if err != nil {
			return "", false, false, err
		}
	}
	fragment := sanitizedHead
	if hasTail {
		fragment += "?" + sanitizedTail
	}
	netloc := redactUserinfo(u.netloc)

	queryChanged := !equalFields(query, sanitizedQuery)
	if netloc == u.netloc && !queryChanged && fragment == u.fragment {
		return "", false, false, nil
	}

	switch {
	case u.fragment == "":
		endsInCredential = lastFieldIsSensitive(query, sanitizedQuery)
	case strings.Contains(u.fragment, "?"):
		endsInCredential = tailRewroteLast
	default:
		endsInCredential = headRewroteLast
	}

	// Only the part that changed is re-serialized, so an untouched query keeps
	// its original encoding.
	u.netloc = netloc
	u.fragment = fragment
	if queryChanged {
		u.query = urlencode(sanitizedQuery)
	}
	return urlunsplit(u), true, endsInCredential, nil
}

// sanitizeFragmentPart runs the field pass on a fragment half holding a `=`
// and the text pass otherwise, reporting whether its last field was rewritten.
func sanitizeFragmentPart(text string, nested bool) (string, bool, error) {
	if !strings.Contains(text, "=") {
		return sanitizeFragmentText(text, nested), false, nil
	}
	fields, err := parseQSL(text, maxURLQueryFields)
	if err != nil {
		return "", false, err
	}
	sanitized := sanitizeURLFields(fields, nested)
	if !equalFields(fields, sanitized) {
		text = urlencode(sanitized)
	}
	return text, lastFieldIsSensitive(fields, sanitized), nil
}

// lastFieldIsSensitive reports whether the last field carries a credential.
// The key alone has to count: an earlier pass may already have redacted the
// value, leaving the comparison nothing to catch.
func lastFieldIsSensitive(fields, sanitized []urlField) bool {
	if len(fields) == 0 {
		return false
	}
	last := len(fields) - 1
	return shouldRedactQueryKey(fields[last].key) || sanitized[last] != fields[last]
}

// sanitizeFragmentText handles fragment text, which can carry an address no
// other pass sees. Past the one-level nesting budget such text is dropped,
// which is also what stops a `#`-chained uri from recursing without end.
func sanitizeFragmentText(text string, nested bool) string {
	if nested {
		return sanitizeURLs(text, false)
	}
	if urlPattern.MatchString(text) {
		return redactedValue
	}
	return text
}

func redactUserinfo(netloc string) string {
	at := strings.LastIndexByte(netloc, '@')
	if at < 0 {
		return netloc
	}
	return encodedRedactedValue + netloc[at:]
}

func sanitizeURLFields(fields []urlField, nested bool) []urlField {
	sanitized := make([]urlField, len(fields))
	for i, field := range fields {
		sanitized[i] = urlField{key: sanitizeURLFieldKey(field.key), value: field.value, keyOnly: field.keyOnly}
		// A key-only field has no value to redact, and keeping it keeps code
		// such as `user?.token` as written.
		if !field.keyOnly {
			sanitized[i].value = sanitizeURLFieldValue(field.key, field.value, nested)
		}
	}
	return sanitized
}

// sanitizeURLFieldKey drops a key that is an address with user info
// (`?//user:pw@host/&page=2`). A key is percent-decoded like a value, so it
// is never parsed again: see sanitizeNestedURLValue.
func sanitizeURLFieldKey(key string) string {
	if strings.Contains(key, "@") && urlPattern.MatchString(key) {
		return redactedValue
	}
	return key
}

func sanitizeURLFieldValue(key, value string, nested bool) string {
	if shouldRedactQueryKey(key) {
		return redactedValue
	}
	// A value can be a field list of its own (`next=password=x`,
	// `a=1;token=x`). Some servers split fields on `;` and others do not, and
	// splitting would publish the tail of `password=pre;fix`, so the whole
	// value goes when any field in it names a credential.
	if namesACredential(value) {
		return redactedValue
	}
	if urlPattern.MatchString(value) {
		if nested {
			return sanitizeNestedURLValue(value)
		}
		return redactedValue
	}
	return value
}

// namesACredential reports whether a field in value names a credential. Only
// a piece with a `=` is a field.
func namesACredential(value string) bool {
	for _, piece := range strings.FieldsFunc(value, func(r rune) bool { return r == ';' || r == '&' }) {
		key, _, isField := strings.Cut(piece, "=")
		if isField && shouldRedactQueryKey(strings.TrimFunc(key, isPythonSpace)) {
			return true
		}
	}
	return false
}

// sanitizeNestedURLValue keeps an address decoded out of a field only when it
// is plain: a scheme, a host and a path. Anything that could carry a
// credential goes whole. Decoding changes where an address's parts end (a
// `%2F` in a password ends the authority before its `@`, a `%26` cuts a
// token short), so a decoded address is never parsed again.
func sanitizeNestedURLValue(value string) string {
	if strings.ContainsFunc(value, endsPlainAddress) {
		return redactedValue
	}
	return value
}

// endsPlainAddress reports whether r can open user info, a field, a query or
// a fragment, carry an encoding, or end a URL match.
func endsPlainAddress(r rune) bool {
	return isPythonSpace(r) || strings.ContainsRune(`"<>?#@;&=%`, r)
}

func equalFields(a, b []urlField) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
