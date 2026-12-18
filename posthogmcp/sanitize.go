// Portions are adapted from AgentCat-derived MCP analytics code in
// PostHog/posthog-js. See THIRD_PARTY_NOTICES.md.

package posthogmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	sensitiveKeyNames = `authorization|cookie|set-cookie|x-api-key|api[-_]?key|api[-_]?token|access[-_]?token|refresh[-_]?token|token|password|secret|client[-_]?secret|private[-_]?key`
	// A JSON string never holds a raw newline, so one cut off by a tool's or
	// the spec's pre-scan cut ends at the line or the text instead of
	// swallowing prose up to the next quote.
	jsonStringValue = `"(?:[^"\\\n]|\\.)*(?:"|\\?(?m:$))`
	// A number runs to the end of its word, so a credential that starts with a
	// digit, as a Mailchimp key can, goes whole.
	jsonScalarValue = jsonStringValue + `|-?\d[\w.+-]*|true|false`
	// What a cut can leave of a bare array item: a sign, or the start of a
	// literal. An array cut there still runs to the end of the text.
	jsonCutArrayItem = `(?:t(?:ru?)?|f(?:a(?:ls?)?)?|n(?:ul?)?|-)`
	pemKeyHint       = "PRIVATE KEY"
	// Once the text's own U+E000 is escaped, every U+E000 left is followed by
	// U+E002, so U+E000 U+E001 can only be a placeholder.
	privateUseRune        = "\uE000"
	escapedPrivateUseRune = "\uE000\uE002"
	keyBlockPlaceholder   = "\uE000\uE001"
)

var (
	// RE2's \b is ASCII-only, so a token glued to a letter like é is redacted
	// here and kept by posthog-python. Over-redacting is the safe side.
	postHogTokenPattern = regexp.MustCompile(`\bph[a-z]_[A-Za-z0-9_-]{20,}\b`)
	sensitiveKeyPattern = regexp.MustCompile(`(?i)^(` + sensitiveKeyNames + `)\n?$`)
	// A tool that returns structuredContent also returns it as JSON text, where
	// a sensitive key is a member inside a string instead of a map key. The key
	// is decoded before matching, so `"pass\u0077ord"` counts. Values that nest
	// objects, and JSON inside a JSON string, are out of scope.
	jsonMemberPattern = regexp.MustCompile(`("((?:[^"\\\n]|\\.)*)"\s*:\s*)(?:` + jsonScalarValue + `|\[(?:\s*(?:` + jsonScalarValue + `|null)\s*,?)*\s*(?:\]|` + jsonCutArrayItem + `?\n?$))`)
	base64DataPrefix  = regexp.MustCompile(`(?i)^data:[^,\s]*;base64,`)
	// A data URL header that runs past the whole sample: its encoding is
	// unknown, so it is treated as binary rather than read from unbounded text.
	dataURLHeaderCutPrefix = regexp.MustCompile(`(?i)^data:[^,\s]*$`)

	// Intent-only structured identifiers. Patterns follow the Python and
	// TypeScript MCP sanitizers: bounded quantifiers, ASCII classes, and
	// horizontal Unicode spaces normalized before matching. Go's RE2 engine
	// has no lookaround, so IPv6 and phone boundaries are checked beside the
	// match instead.
	unicodeHorizontalSpacePattern = regexp.MustCompile("[\u00a0\u1680\u2000-\u200a\u202f\u205f\u3000]")
	emailPattern                  = regexp.MustCompile(`[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,255}\.[A-Za-z]{2,24}`)
	ipv4Pattern                   = regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`)
	creditCardCandidatePattern    = regexp.MustCompile(`\b\d(?:[ ./-]?\d){12,}\b`)
	digitGroupPattern             = regexp.MustCompile(`\d+`)
	ssnPattern                    = regexp.MustCompile(`\b\d{3}[ .-]\d{2}[ .-]\d{4}\b`)

	// One pattern with four alternatives, as in Python: a single pass, so each
	// alternative's lookbehind sees the original text rather than an earlier
	// alternative's redaction.
	ipv6Pattern = lookaroundPattern{
		lookaround("", `(?:[0-9A-Fa-f]{1,4}:){7}[0-9A-Fa-f]{1,4}`, ""),
		lookaround(":", `(?:[0-9A-Fa-f]{1,4}:){1,7}:`, ":"),
		lookaround(":", `(?:[0-9A-Fa-f]{1,4}:){1,6}:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,5}`, ""),
		lookaround(":", `::(?:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,6})`, ""),
	}
	phoneNANPPattern = lookaroundPattern{
		lookaround("+", `(?:\+?1[ ./-]?)?(?:\(\d{3}\)[ ./-]?|\d{3}[ ./-])\d{3}[ ./-]\d{4}`, ""),
	}
	phoneIntlPattern = lookaroundPattern{
		lookaround("", `\+\d{1,3}(?:[ ./()-]{0,2}\d){7,13}`, ""),
	}
)

func normalizePayload(field string, value any) (normalized any, err error) {
	if value == nil {
		return nil, nil
	}

	data, err := encodePayload(value)
	if err != nil {
		return nil, packageError("normalize "+field, err)
	}
	return normalizeEncoded(field, data)
}

func normalizeEncoded(field string, data []byte) (normalized any, err error) {
	if len(data) > maxNormalizeBytes {
		if field == "Response" {
			if redacted, ok := redactOversizedResponse(data); ok {
				return redacted, nil
			}
		}
		if field == "Parameters" || field == "Response" {
			return oversizedPayloadValue, nil
		}
		return nil, fmt.Errorf("posthogmcp: %s exceeds MCP analytics input limit", field)
	}

	normalized, err = decodeJSON(data)
	if err != nil {
		return nil, packageError("normalize "+field, err)
	}
	return normalized, nil
}

func decodeJSON(data []byte) (value any, err error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	err = decoder.Decode(&value)
	return value, err
}

// redactOversizedResponse rescues a response whose JSON is over the normalize
// cap only because of media, such as a typed MCP result that
// redactMediaBeforeNormalize cannot see into. It reads each content block's
// type through raw JSON without building the decoded tree, swaps media blocks
// for their placeholders, and reports whether the result fits the cap. A
// response over maxRedactBytes or with more than maxRedactBlocks content
// blocks is not rescued, which bounds what a hostile result can make it decode.
func redactOversizedResponse(data []byte) (any, bool) {
	if len(data) > maxRedactBytes {
		return nil, false
	}
	var response map[string]json.RawMessage
	if json.Unmarshal(data, &response) != nil {
		return nil, false
	}
	content, ok := decodeBlocks(response["content"])
	if !ok {
		return nil, false
	}

	swapped := false
	for i, raw := range content {
		// Maps, not a struct: struct fields match keys case-insensitively, while
		// redactedMediaBlock reads the exact "type" key of the decoded block.
		var block, resource map[string]json.RawMessage
		var blockType string
		_ = json.Unmarshal(raw, &block)
		_ = json.Unmarshal(block["type"], &blockType)
		_ = json.Unmarshal(block["resource"], &resource)
		_, hasBlob := resource["blob"]
		message, ok := mediaRedactionMessage(blockType, hasBlob)
		if !ok {
			continue
		}
		placeholder, err := json.Marshal(redactedContentBlock(message))
		if err != nil {
			return nil, false
		}
		content[i] = placeholder
		swapped = true
	}
	if !swapped {
		return nil, false
	}

	var err error
	if response["content"], err = json.Marshal(content); err != nil {
		return nil, false
	}
	encoded, err := json.Marshal(response)
	if err != nil || len(encoded) > maxNormalizeBytes {
		return nil, false
	}
	redacted, err := decodeJSON(encoded)
	return redacted, err == nil
}

// decodeBlocks reads a JSON array one element at a time, so it stops at
// maxRedactBlocks instead of growing with the input.
func decodeBlocks(data json.RawMessage) ([]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return nil, false
	}
	var blocks []json.RawMessage
	for decoder.More() {
		var block json.RawMessage
		if len(blocks) == maxRedactBlocks || decoder.Decode(&block) != nil {
			return nil, false
		}
		blocks = append(blocks, block)
	}
	return blocks, true
}

// encodePayload pays for one json.Marshal in the common case. When that fails,
// maps keep every entry that encodes and mark the ones that do not, so a NaN,
// cycle, or func in one value never drops the whole event.
func encodePayload(value any) ([]byte, error) {
	data, err := marshalJSONSafely(value)
	if err == nil {
		return data, nil
	}
	return marshalJSONSafely(encodableValue(value, map[uintptr]bool{}))
}

// encodableValue walks only the maps and sequences that fail to encode.
// ancestors holds the maps and slices on the current path, so one that
// contains itself becomes a marker.
func encodableValue(value any, ancestors map[uintptr]bool) any {
	if _, err := marshalJSONSafely(value); err == nil {
		return value
	}
	v := reflect.ValueOf(value)
	kind := v.Kind()
	isObject := kind == reflect.Map && v.Type().Key().Kind() == reflect.String
	if !isObject && kind != reflect.Slice && kind != reflect.Array {
		return fmt.Sprintf("[Unserializable: %T]", value)
	}
	if kind != reflect.Array {
		if ancestors[v.Pointer()] {
			return "[Circular ~]"
		}
		ancestors[v.Pointer()] = true
		defer delete(ancestors, v.Pointer())
	}

	if isObject {
		result := make(map[string]any, v.Len())
		for entries := v.MapRange(); entries.Next(); {
			result[entries.Key().String()] = encodableValue(entries.Value().Interface(), ancestors)
		}
		return result
	}
	result := make([]any, v.Len())
	for i := range result {
		result[i] = encodableValue(v.Index(i).Interface(), ancestors)
	}
	return result
}

func marshalJSONSafely(value any) (data []byte, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			data = nil
			err = fmt.Errorf("JSON marshaler panic (%T)", recovered)
		}
	}()
	return json.Marshal(value)
}

func packageError(stage string, cause error) error {
	message := fmt.Sprintf("posthogmcp: %s: %T", stage, cause)
	return errors.New(truncateUTF8(message, maxReturnedErrorBytes))
}

func sanitizeCapturedValue(value any) any {
	return sanitizeValue(value, sanitizeString)
}

// sanitizeMetadataValue is for caller-owned metadata (custom properties,
// groups, $set). Like resource names, it skips the secret detector, which
// would redact nanoid-style group and record IDs.
func sanitizeMetadataValue(value any) any {
	return sanitizeValue(value, sanitizeResourceName)
}

func sanitizeValue(value any, sanitize func(string) string) any {
	switch value := value.(type) {
	case string:
		return sanitize(value)
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = sanitizeValue(item, sanitize)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, item := range value {
			if sensitiveKeyPattern.MatchString(key) {
				result[key] = redactedValue
			} else {
				result[key] = sanitizeValue(item, sanitize)
			}
		}
		return result
	default:
		return value
	}
}

// sanitizeKeyedValue is sanitizeCapturedValue that also redacts and bounds
// object keys. When that makes keys of one object equal, the entry whose key as
// received sorts first is kept.
func sanitizeKeyedValue(value any) any {
	switch value := value.(type) {
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = sanitizeKeyedValue(item)
		}
		return result
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		result := make(map[string]any, len(value))
		for _, key := range keys {
			kept := boundedName(key)
			if _, taken := result[kept]; taken {
				continue
			}
			if sensitiveKeyPattern.MatchString(key) {
				result[kept] = redactedValue
			} else {
				result[kept] = sanitizeKeyedValue(value[key])
			}
		}
		return result
	default:
		return sanitizeCapturedValue(value)
	}
}

func redactIntent(value string) string {
	result := unicodeHorizontalSpacePattern.ReplaceAllString(value, " ")
	result = emailPattern.ReplaceAllString(result, redactedValue)
	result = ipv4Pattern.ReplaceAllString(result, redactedValue)
	result = ipv6Pattern.redact(result)
	result = creditCardCandidatePattern.ReplaceAllStringFunc(result, redactCardInMatch)
	result = ssnPattern.ReplaceAllString(result, redactedValue)
	result = phoneNANPPattern.redact(result)
	result = phoneIntlPattern.redact(result)
	return result
}

// A lookaroundPattern is a Python regex whose alternatives are guarded by
// lookbehind and lookahead, which RE2 lacks. Each alternative is anchored at
// every position its lookbehind allows, with the lookahead consumed as a
// trailing class, so RE2's leftmost-first submatch picks the match Python's
// backtracking would: `2001:db8::1:8080x` gives up `:8080` to match.
type lookaroundPattern []lookaroundAlternative

type lookaroundAlternative struct {
	notAfter string
	anchored *regexp.Regexp
}

// lookaround builds an alternative that may not follow an ASCII word
// character or one of notAfter, nor precede an ASCII word character or one of
// notBefore.
func lookaround(notAfter, body, notBefore string) lookaroundAlternative {
	return lookaroundAlternative{
		notAfter: notAfter,
		anchored: regexp.MustCompile(`^(` + body + `)(?:[^\w` + notBefore + `]|$)`),
	}
}

func (pattern lookaroundPattern) redact(value string) string {
	var b strings.Builder
	last := 0
	for start := 0; start < len(value); start++ {
		if !mayStartStructuredID(value[start]) {
			continue
		}
		end := pattern.matchEnd(value, start)
		if end < 0 {
			continue
		}
		b.WriteString(value[last:start])
		b.WriteString(redactedValue)
		last = end
		start = end - 1
	}
	if last == 0 {
		return value
	}
	b.WriteString(value[last:])
	return b.String()
}

// mayStartStructuredID reports whether an IPv6 or phone alternative can begin
// at c, so redact skips anchored matching over ordinary prose.
func mayStartStructuredID(c byte) bool {
	return isHexDigit(c) || c == ':' || c == '+' || c == '('
}

func (pattern lookaroundPattern) matchEnd(value string, start int) int {
	before, _ := utf8.DecodeLastRuneInString(value[:start])
	for _, alternative := range pattern {
		if start > 0 && (isASCIIWord(before) || strings.ContainsRune(alternative.notAfter, before)) {
			continue
		}
		if loc := alternative.anchored.FindStringSubmatchIndex(value[start:]); loc != nil {
			return start + loc[3]
		}
	}
	return -1
}

func isASCIIWord(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
}

func redactCardInMatch(text string) string {
	groups := digitGroupPattern.FindAllStringIndex(text, -1)
	if len(groups) == 0 {
		return text
	}

	var b strings.Builder
	cursor := 0
	for first := 0; first < len(groups); {
		digits := ""
		matchedLast := -1
		for last := first; last < len(groups); last++ {
			digits += text[groups[last][0]:groups[last][1]]
			if len(digits) > 19 {
				break
			}
			if len(digits) >= 13 && passesLuhn(digits) {
				matchedLast = last
			}
		}
		if matchedLast >= 0 {
			b.WriteString(text[cursor:groups[first][0]])
			b.WriteString(redactedValue)
			cursor = groups[matchedLast][1]
			first = matchedLast + 1
			continue
		}
		first++
	}
	b.WriteString(text[cursor:])
	return b.String()
}

func passesLuhn(digits string) bool {
	total := 0
	double := false
	for index := len(digits) - 1; index >= 0; index-- {
		digit := int(digits[index] - '0')
		if digit < 0 || digit > 9 {
			return false
		}
		if double {
			digit *= 2
			if digit > 9 {
				digit -= 9
			}
		}
		total += digit
		double = !double
	}
	return total%10 == 0
}

func sanitizeString(value string) string {
	if isBinaryBlob(value) {
		return binaryRedactedValue
	}
	return sanitizeURLs(redactCredentials(value, keepKnownFormats), true)
}

func isBinaryBlob(value string) bool {
	return len(value) >= largeBinaryGateBytes && isBase64Like(value)
}

// redactCredentials runs before the URL pass, because rewriting a URL changes
// the text these detectors match: it percent-encodes the `/` in front of a
// `?ref=/phx_...` token, and can grow a word past the known-format scan window.
// knownFormats runs once key blocks are out, so a key glued to a block's
// header cannot take it, and before the PostHog token pass, which would take
// the head of a key glued after a PostHog token.
func redactCredentials(value string, knownFormats func(string) string) string {
	if !strings.Contains(value, pemKeyHint) {
		return redactSecretTokens(postHogTokenPattern.ReplaceAllString(knownFormats(redactSensitiveJSONMembers(value)), redactedValue))
	}
	return redactCredentialsAroundKeyBlocks(value, knownFormats)
}

func keepKnownFormats(value string) string { return value }

// redactCredentialsAroundKeyBlocks goes through key blocks first, so a block
// under a credential key is gone whole before the JSON pass stops at its first
// raw newline. A block stands in as keyBlockPlaceholder until the word-level
// detectors have run: its markers held spaces, so the words on either side of
// it are still judged apart, and a key glued to a block cannot hide in a word
// too long to scan. The text's own U+E000 is escaped meanwhile, so no
// character of the input is read as a block.
func redactCredentialsAroundKeyBlocks(value string, knownFormats func(string) string) string {
	keepBlock := func(member string) string {
		if strings.Contains(member, keyBlockPlaceholder) || pemBlockPattern.MatchString(member) {
			return keyBlockPlaceholder
		}
		return redactedValue
	}
	value = strings.ReplaceAll(value, privateUseRune, escapedPrivateUseRune)
	value = pemBlockPattern.ReplaceAllString(redactJSONMembersBeforeKeyBlocks(value, keepBlock), keyBlockPlaceholder)
	value = postHogTokenPattern.ReplaceAllString(knownFormats(redactJSONMembers(value, redactAny, keepBlock)), redactedValue)
	pieces := strings.Split(value, keyBlockPlaceholder)
	for i, piece := range pieces {
		pieces[i] = redactSecretTokens(strings.ReplaceAll(piece, escapedPrivateUseRune, privateUseRune))
	}
	return strings.Join(pieces, redactedValue)
}

func redactedMember(string) string { return redactedValue }

func redactAny(string) bool { return true }

// redactSensitiveJSONMembers replaces the value of each JSON member whose
// decoded key is sensitive with "[redacted]", keeping the JSON valid.
func redactSensitiveJSONMembers(value string) string {
	return redactJSONMembers(value, redactAny, redactedMember)
}

// redactJSONMembersBeforeKeyBlocks is the JSON pass on text that still holds
// its key blocks. A block whose header and footer sit in different strings
// takes the brackets between them, so a credential array before it is
// redacted here first, keeping the header of a block it opens so the block
// pass still takes the key material after it. A string that opens a block it
// does not close is left to the block pass, which takes the block whole even
// when the string stops at a raw newline.
func redactJSONMembersBeforeKeyBlocks(value string, mark func(member string) string) string {
	return redactJSONMembers(value, func(member string) bool {
		return !strings.HasPrefix(member, `"`) || unclosedKeyBlockHeader(member) == ""
	}, func(member string) string {
		if header := unclosedKeyBlockHeader(member); header != "" {
			return header
		}
		return mark(member)
	})
}

// unclosedKeyBlockHeader returns the header of a key block that text opens
// without a footer after it, or "". Only the last block can run to the end
// without one.
func unclosedKeyBlockHeader(text string) string {
	blocks := pemBlockPattern.FindAllString(text, -1)
	if len(blocks) == 0 || pemClosedBlockPattern.MatchString(blocks[len(blocks)-1]) {
		return ""
	}
	return pemHeaderPattern.FindString(blocks[len(blocks)-1])
}

// redactJSONMembers replaces each sensitive member whose value redacts accepts
// with the string mark returns for it.
func redactJSONMembers(value string, redacts func(member string) bool, mark func(member string) string) string {
	var result strings.Builder
	last := 0
	for _, match := range jsonMemberPattern.FindAllStringSubmatchIndex(value, -1) {
		prefixEnd, keyStart, keyEnd := match[3], match[4], match[5]
		if !sensitiveKeyPattern.MatchString(decodeJSONKey(value[keyStart:keyEnd])) || !redacts(value[prefixEnd:match[1]]) {
			continue
		}
		result.WriteString(value[last:prefixEnd])
		result.WriteString(`"` + mark(value[prefixEnd:match[1]]) + `"`)
		last = match[1]
	}
	if last == 0 {
		return value
	}
	result.WriteString(value[last:])
	return result.String()
}

func decodeJSONKey(key string) string {
	if !strings.Contains(key, `\`) {
		return key
	}
	var decoded string
	if json.Unmarshal([]byte(`"`+key+`"`), &decoded) != nil {
		return key
	}
	return decoded
}

// redactSecretTokens redacts each space-separated word that reads as a
// credential, so an error message keeps its diagnostic prose.
func redactSecretTokens(value string) string {
	words := strings.Split(value, " ")
	changed := false
	for i, word := range words {
		if isSecretWord(word) {
			words[i] = redactedValue
			changed = true
		}
	}
	if !changed {
		return value
	}
	return strings.Join(words, " ")
}

// isSecretWord judges a word without this sanitizer's own markers: a value
// can be sanitized twice, and the marker's character mix alone can push a
// short uri like `resource:guide?token=%5Bredacted%5D` over the entropy bar.
func isSecretWord(word string) bool {
	word = strings.ReplaceAll(word, encodedRedactedValue, "")
	word = strings.ReplaceAll(word, redactedValue, "")
	return word != "" && looksLikeSecret(word)
}

// boundedFreeText is sanitizeFreeText cut to limit, at a cost that follows the
// limit rather than the input. Text past limit plus a margin is cut before the
// passes run, as keptByBothScans says. Cutting once and keeping the first limit
// bytes would let redactions that shrink the start pull a split match into what
// is kept.
func boundedFreeText(value string, limit int) string {
	if len(value) <= limit+scanMarginBytes {
		return truncateUTF8(sanitizeFreeText(value), limit)
	}
	if isBinaryBlob(value) {
		return binaryRedactedValue
	}
	head := prefixUTF8(value, limit+scanMarginBytes)
	kept := keptByBothScans(value, head, prefixUTF8(value, limit), sanitizeFreeText)
	return truncateUTF8(kept+truncationSuffix, limit)
}

// withoutOpenURLAuthority drops a trailing URL whose authority runs to the end
// of value. Both scans cut before such a URL's `@` can show, so neither redacted
// its user info, and agreeing on a prefix that stops inside an authority proves
// nothing about the part past the cut. The URL sanitizer reads a query or
// fragment value once decoded, so the last word is also checked once decoded,
// and an encoded URL opened there drops the whole word.
func withoutOpenURLAuthority(value string) string {
	if start, open := openURLAuthority(value); open {
		return value[:start]
	}
	wordStart := 0
	if space := strings.LastIndexFunc(value, isPythonSpace); space >= 0 {
		_, size := utf8.DecodeRuneInString(value[space:])
		wordStart = space + size
	}
	if _, open := openURLAuthority(string(percentDecode(value[wordStart:]))); open {
		return value[:wordStart]
	}
	return value
}

// openURLAuthority reports where the last URL in value starts and whether its
// authority runs to the end of value.
func openURLAuthority(value string) (start int, open bool) {
	starts := urlAuthorityOpening.FindAllStringIndex(value, -1)
	if len(starts) == 0 {
		return 0, false
	}
	last := starts[len(starts)-1]
	return last[0], !urlAuthorityEnd.MatchString(value[last[1]:])
}

func commonPrefix(a, b string) string {
	end := 0
	for end < len(a) {
		_, size := utf8.DecodeRuneInString(a[end:])
		if !strings.HasPrefix(b[end:], a[end:end+size]) {
			break
		}
		end += size
	}
	return a[:end]
}

// sanitizeFreeText sanitizes agent-narrated text such as the intent, in an
// order where each step protects the next. The binary gate runs first, because
// a redaction spliced into a base64 blob stops it looking like base64.
// Credentials run before structured PII, which reads the middle of
// `phx_AAAA-415-555-0142-AAAA` as a phone number and would leave the token's
// halves behind. PII runs before URLs, because a rewritten URL percent-encodes
// the `@` the email pattern needs.
func sanitizeFreeText(value string) string {
	if isBinaryBlob(value) {
		return binaryRedactedValue
	}
	return sanitizeURLs(redactIntent(redactCredentials(value, keepKnownFormats)), true)
}

// sanitizeResourceName sanitizes a tool name or resource uri without the
// entropy detector, which reads a name like `Get_Organization_Memberships`
// as a credential and would cost every per-tool metric.
func sanitizeResourceName(value string) string {
	return sanitizeURLs(postHogTokenPattern.ReplaceAllString(value, redactedValue), true)
}

// isBase64Like follows the sdk-specs binary check, which reads only the first
// and last binaryAlphabetSampleBytes so that its cost stays flat as the value
// grows: a `;base64,` data URL whose header ends within the first sample, a
// data URL whose header outruns that sample (judged binary, since the spec's
// header test would need an unbounded scan), or text whose two samples, once
// trailing `=` is set aside, share one alphabet.
func isBase64Like(value string) bool {
	head := prefixUTF8(value, binaryAlphabetSampleBytes)
	if base64DataPrefix.MatchString(head) || dataURLHeaderCutPrefix.MatchString(head) {
		return true
	}
	value = strings.TrimRight(value, "=")
	if value == "" {
		return false
	}
	sampleLength := min(len(value), binaryAlphabetSampleBytes)
	first, last := value[:sampleLength], value[len(value)-sampleLength:]
	return (inAlphabet(first, isBase64Byte) && inAlphabet(last, isBase64Byte)) ||
		(inAlphabet(first, isBase64URLByte) && inAlphabet(last, isBase64URLByte))
}

func inAlphabet(sample string, member func(byte) bool) bool {
	for i := 0; i < len(sample); i++ {
		if !member(sample[i]) {
			return false
		}
	}
	return true
}

func isBase64Byte(b byte) bool {
	return isAlphanumeric(b) || b == '+' || b == '/' || b == '\r' || b == '\n'
}

func isBase64URLByte(b byte) bool {
	return isAlphanumeric(b) || b == '-' || b == '_'
}

func isAlphanumeric(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
}

func sanitizeResponse(value any) any {
	sanitized := sanitizeCapturedValue(value)
	response, ok := sanitized.(map[string]any)
	if !ok {
		return sanitized
	}

	result := cloneMap(response)
	if content, ok := result["content"].([]any); ok {
		sanitizedContent := make([]any, len(content))
		for i, block := range content {
			sanitizedContent[i] = sanitizeContentBlock(block)
		}
		result["content"] = sanitizedContent
	}
	return result
}

// Redact media in common decoded MCP responses before JSON normalization so
// large binary fields are not serialized and decoded merely to be discarded.
func redactMediaBeforeNormalize(value any) any {
	response, ok := value.(map[string]any)
	if !ok {
		return value
	}
	var content []any
	switch blocks := response["content"].(type) {
	case []any:
		content = blocks
	case []map[string]any:
		content = make([]any, len(blocks))
		for i, block := range blocks {
			content[i] = block
		}
	default:
		return value
	}

	redacted := make([]any, len(content))
	changed := false
	for i, block := range content {
		redacted[i] = block
		if object, ok := block.(map[string]any); ok {
			if replacement, ok := redactedMediaBlock(object); ok {
				redacted[i] = replacement
				changed = true
			}
		}
	}
	if !changed {
		return value
	}
	result := cloneMap(response)
	result["content"] = redacted
	return result
}

func redactedMediaBlock(block map[string]any) (map[string]any, bool) {
	blockType, _ := block["type"].(string)
	resource, _ := block["resource"].(map[string]any)
	_, hasBlob := resource["blob"]
	message, ok := mediaRedactionMessage(blockType, hasBlob)
	if !ok {
		return nil, false
	}
	return redactedContentBlock(message), true
}

func mediaRedactionMessage(blockType string, hasBlob bool) (string, bool) {
	switch blockType {
	case "image":
		return "[image content redacted - not supported by PostHog MCP analytics]", true
	case "audio":
		return "[audio content redacted - not supported by PostHog MCP analytics]", true
	case "resource":
		if hasBlob {
			return "[binary resource content redacted - not supported by PostHog MCP analytics]", true
		}
	}
	return "", false
}

func sanitizeContentBlock(value any) any {
	block, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if replacement, ok := redactedMediaBlock(block); ok {
		return replacement
	}

	contentType, _ := block["type"].(string)
	switch contentType {
	case "text", "resource_link", "resource":
		return sanitizeCapturedValue(block)
	default:
		return redactedContentBlock(fmt.Sprintf(
			"[unsupported content type %q redacted - not supported by PostHog MCP analytics]",
			contentType,
		))
	}
}

func redactedContentBlock(message string) map[string]any {
	return map[string]any{"type": "text", "text": message}
}

func cloneMap(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}
