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
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	sensitiveKeyNames = `authorization|cookie|set-cookie|x-api-key|api[-_]?key|api[-_]?token|access[-_]?token|refresh[-_]?token|token|password|secret|client[-_]?secret|private[-_]?key`
	// A JSON string never holds a raw newline, so one cut off by a tool's or
	// the spec's pre-scan cut ends at the line or the text instead of
	// swallowing prose up to the next quote.
	jsonStringChar  = `(?:[^"\\\n]|\\.)`
	jsonStringValue = `"` + jsonStringChar + `*(?:"|\\?(?m:$))`
	jsonScalarValue = jsonStringValue + `|-?\d[\d.eE+-]*|true|false`
	// What a cut can leave of a bare array item: a sign, or the start of a literal.
	jsonCutArrayItem = `(?:t(?:ru?)?|f(?:a(?:ls?)?)?|n(?:ul?)?|-)`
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
	jsonMemberPattern = regexp.MustCompile(`("(` + jsonStringChar + `*)"\s*:\s*)(?:` + jsonScalarValue + `|\[(?:\s*(?:` + jsonScalarValue + `|null)\s*,?)*\s*(?:\]|` + jsonCutArrayItem + `?\n?$))`)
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
	if err == nil && len(data) > maxNormalizeBytes {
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
	if err != nil {
		return nil, packageError("normalize "+field, err)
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
	return sanitizeURLs(redactCredentials(value), true)
}

func isBinaryBlob(value string) bool {
	return len(value) >= largeBinaryGateBytes && isBase64Like(value)
}

// redactCredentials runs before the URL pass, because rewriting a URL changes
// the text these detectors match: it percent-encodes the `/` in front of a
// `?ref=/phx_...` token, and can grow a word past the known-format scan window.
//
// A PEM block holds spaces, so the words on either side of it are judged
// apart, as they were before the block became one marker.
func redactCredentials(value string) string {
	pieces := redactPEMAndSensitiveJSONMembers(value)
	for i, piece := range pieces {
		pieces[i] = redactSecretTokens(postHogTokenPattern.ReplaceAllString(piece, redactedValue))
	}
	return strings.Join(pieces, redactedValue)
}

// A redactionSpan is a range of the original text to replace. A member span
// stands for a JSON value, so it owns the quotes around the replacement. A PEM
// span owns none, so the quotes of the string it sits in stay where they are.
type redactionSpan struct {
	start, end int
	quoted     bool
}

// redactPEMAndSensitiveJSONMembers finds PEM blocks and sensitive JSON members
// on the original text and redacts their union. It returns the text between
// the PEM blocks, for the caller to join with the marker. A member ends at a
// raw newline, so redacting members first would leave the rest of a block
// written on lines of its own under a sensitive key.
func redactPEMAndSensitiveJSONMembers(value string) []string {
	spans := pemBlocks(value)
	for _, match := range jsonMemberPattern.FindAllStringSubmatchIndex(value, -1) {
		prefixEnd, keyStart, keyEnd := match[3], match[4], match[5]
		if sensitiveKeyPattern.MatchString(decodeJSONKey(value[keyStart:keyEnd])) {
			spans = append(spans, redactionSpan{start: prefixEnd, end: match[1], quoted: true})
		}
	}
	if len(spans) == 0 {
		return []string{value}
	}
	slices.SortFunc(spans, func(a, b redactionSpan) int { return a.start - b.start })

	var pieces []string
	var piece strings.Builder
	last := 0
	for i := 0; i < len(spans); {
		merged := spans[i]
		opensQuote := merged.quoted
		for i++; i < len(spans) && spans[i].start < merged.end; i++ {
			if spans[i].end > merged.end {
				merged.end, merged.quoted = spans[i].end, spans[i].quoted
			}
		}
		piece.WriteString(value[last:merged.start])
		if opensQuote {
			piece.WriteString(`"` + redactedValue)
			if merged.quoted {
				piece.WriteByte('"')
			}
		} else {
			pieces = append(pieces, piece.String())
			piece.Reset()
		}
		last = merged.end
	}
	piece.WriteString(value[last:])
	return append(pieces, piece.String())
}

// pemBlocks finds each PEM block. One that opens inside a JSON string ends with
// that string, so it never takes the quote and brackets that close it. A block
// that stops anywhere else, such as a raw newline or a quote followed by more
// text, was in plain text, where a quote is only a character.
func pemBlocks(value string) []redactionSpan {
	var spans []redactionSpan
	inString, escaped := false, false
	for pos := 0; ; {
		header := pemHeaderPattern.FindStringIndex(value[pos:])
		if header == nil {
			return spans
		}
		start, bodyStart := pos+header[0], pos+header[1]
		for i := pos; i < start; i++ {
			switch c := value[i]; {
			case c == '\n':
				inString, escaped = false, false
			case escaped:
				escaped = false
			case inString && c == '\\':
				escaped = true
			case c == '"':
				inString = !inString
			}
		}
		body := value[bodyStart:]
		length, closedByString := 0, false
		if inString {
			length = len(pemBodyInStringPattern.FindString(body))
		}
		if inString && length == 0 {
			length = len(pemCutInStringPattern.FindString(body))
			inString = jsonStringEndPattern.MatchString(body[length:])
			closedByString = inString && length < len(body)
		}
		if !inString {
			length = len(pemBodyPattern.FindString(body))
		}
		pos, escaped = bodyStart+length, false
		spans = append(spans, redactionSpan{start: start, end: pos})
		if closedByString {
			var lines []redactionSpan
			lines, pos, inString = pemLinesInLaterStrings(value, pos)
			if inString {
				spans = append(spans, lines...)
			} else {
				spans[len(spans)-1].end = pos
			}
		}
	}
}

// pemLinesInLaterStrings carries on a block whose JSON string closed at from,
// before its footer, as a key split into an array of lines does. When a footer
// comes before the next header, every string value up to it is redacted, and
// the keys and punctuation between them stay. A footer outside a string means
// the text was plain after all, and the whole way to it goes. Without a footer
// before the next header, the lines that follow in the same array are still
// redacted, since the footer may sit past a cut.
func pemLinesInLaterStrings(value string, from int) (lines []redactionSpan, end int, inString bool) {
	marker := pemMarkerPattern.FindStringIndex(value[from:])
	if marker == nil || strings.HasPrefix(value[from+marker[0]:], pemHeaderStart) {
		stop := len(value)
		if marker != nil {
			stop = from + marker[0]
		}
		return pemFollowingArrayStrings(value[:stop], from)
	}
	footerStart, footerEnd := from+marker[0], from+marker[1]
	open, escaped := from, false
	inString = true
	for i := from; i < footerStart; i++ {
		switch c := value[i]; {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c != '"':
		case !inString:
			inString, open = true, i+1
		default:
			inString = false
			if open < i && !jsonKeyEndPattern.MatchString(value[i+1:]) {
				lines = append(lines, redactionSpan{start: open, end: i})
			}
		}
	}
	if !inString {
		return nil, footerEnd, false
	}
	return append(lines, redactionSpan{start: open, end: footerEnd}), footerEnd, true
}

// pemFollowingArrayStrings redacts the strings that follow, in the same array,
// the one that closed at from. A string followed by a colon is a key of the
// enclosing object, so the array has ended and the lines with it. It reports
// from as the closing quote of the last line, for the caller to carry on from.
func pemFollowingArrayStrings(value string, from int) (lines []redactionSpan, end int, inString bool) {
	lines, end = []redactionSpan{}, from
	for end < len(value) {
		after := end + 1
		loc := jsonNextStringPattern.FindStringSubmatchIndex(value[after:])
		if loc == nil || jsonKeyEndPattern.MatchString(value[after+loc[1]:]) {
			return lines, end, true
		}
		lines = append(lines, redactionSpan{start: after + loc[2], end: after + loc[3]})
		end = after + loc[3]
	}
	return lines, end, true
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
// passes run, so it is redacted twice, cut there and cut at limit, and only
// their common prefix is kept: a match split by the cut at limit is redacted in
// the first result and raw in the second, and one split by the margin cut lies
// past the end of the second, so neither reaches the event. Cutting once and
// keeping the first limit bytes would let redactions that shrink the start pull
// a split match into what is kept.
func boundedFreeText(value string, limit int) string {
	scanEnd := limit + scanMarginBytes
	if len(value) <= scanEnd {
		return truncateUTF8(sanitizeFreeText(value), limit)
	}
	if isBinaryBlob(value) {
		return binaryRedactedValue
	}
	withMargin := sanitizeFreeText(prefixUTF8(value, scanEnd))
	if start, unfinished := unfinishedCredentialStart(value, scanEnd, limit); unfinished {
		return truncateUTF8(commonPrefix(withMargin, sanitizeFreeText(value[:start]))+redactedValue+truncationSuffix, limit)
	}
	atLimit := sanitizeFreeText(prefixUTF8(value, limit))
	return truncateUTF8(commonPrefix(withMargin, atLimit)+truncationSuffix, limit)
}

// unfinishedCredentialStart returns where the word crossing the cut at scanEnd
// starts, when limit keeps that start and the word opens a credential neither
// scan saw the end of. The common-prefix argument holds only for a match no
// longer than the margin.
func unfinishedCredentialStart(value string, scanEnd, limit int) (start int, unfinished bool) {
	head := prefixUTF8(value, scanEnd)
	if next, _ := utf8.DecodeRuneInString(value[len(head):]); isPythonSpace(next) {
		return 0, false
	}
	if space := strings.LastIndexFunc(head, isPythonSpace); space >= 0 {
		_, size := utf8.DecodeRuneInString(head[space:])
		start = space + size
	}
	if start >= limit {
		return 0, false
	}
	if opensCredentialAwaitingItsEnd(head[start:]) {
		return start, true
	}
	return 0, false
}

// opensCredentialAwaitingItsEnd reports whether word opens a credential that
// matches only once its far end shows: a JWT its second `.`, URL user info its
// `@`. The URL sanitizer decodes query and fragment values, so the word is also
// checked once decoded.
func opensCredentialAwaitingItsEnd(word string) bool {
	if strings.Contains(word, jwtOpening) {
		return true
	}
	for _, text := range []string{word, string(percentDecode(word))} {
		if _, open := openURLAuthority(text); open {
			return true
		}
	}
	return false
}

// openURLAuthority reports where the last URL in value starts and whether its
// authority runs to the end of value.
func openURLAuthority(value string) (start int, open bool) {
	starts := urlAuthority.FindAllStringIndex(value, -1)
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
	return sanitizeURLs(redactIntent(redactCredentials(value)), true)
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
