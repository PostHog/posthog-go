package posthogmcp

import (
	"regexp"
	"strings"
)

// A round's ids, methods, and messages are redacted and then cut, at a cost that
// follows the limit and not the text: a client picks the ids of its answers.
// Limits count characters.

var (
	pemBlockPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]{0,40}PRIVATE KEY-----|\z)`)
	// The escape in front of a key that follows encoded text, as in `%3Dsk-...` or `\nsk-...`.
	escapeBeforeKey = regexp.MustCompile(`(?:%[0-9A-Fa-f]{2}|\\[a-z])\z`)
	// No URL contains these, so they end the word a credential is in.
	wordEnds = " \t\n\v\f\r<>\""
)

const jwtOpening = "eyJ"

// boundedName is an id or a method as captured. A name skips the entropy
// detector, which reads `Get_Organization_Memberships` as a credential.
func boundedName(name string) string {
	return boundedRunes(name, maxInputName, sanitizeName)
}

func boundedMessage(message string) string {
	return boundedRunes(message, maxInputMessage, func(text string) string {
		return sanitizeFreeText(redactKnownSecrets(text))
	})
}

func sanitizeName(name string) string {
	return sanitizeResourceName(redactKnownSecrets(redactSensitiveJSONMembers(name)))
}

// redactKnownSecrets replaces credentials of a known format.
func redactKnownSecrets(value string) string {
	value = pemBlockPattern.ReplaceAllString(value, redactedValue)
	var b strings.Builder
	start := 0
	for start < len(value) {
		loc := knownSecretPattern.FindStringIndex(value[start:])
		if loc == nil {
			break
		}
		from, to := start+loc[0], start+loc[1]
		// `task-...` is a word of its own, not an `sk-` key.
		if strings.HasPrefix(value[from:], "sk-") && from > 0 && isAlphanumeric(value[from-1]) &&
			!escapeBeforeKey.MatchString(value[max(0, from-3):from]) {
			b.WriteString(value[start : from+1])
			start = from + 1
			continue
		}
		b.WriteString(value[start:from])
		b.WriteString(redactedValue)
		start = to
	}
	b.WriteString(value[start:])
	return b.String()
}

// boundedRunes is sanitize over no more of value than limit and a margin, cut to
// limit, as keptByBothScans says.
func boundedRunes(value string, limit int, sanitize func(string) string) string {
	if isBinaryBlob(value) {
		return binaryRedactedValue
	}
	head := prefixRunes(value, limit+scanMarginBytes)
	if len(head) == len(value) {
		return truncateRunes(sanitize(value), limit)
	}
	return truncateRunes(keptByBothScans(value, head, prefixRunes(value, limit), sanitize)+truncationSuffix, limit)
}

// keptByBothScans is what sanitize keeps of value when head and atLimit, two
// prefixes of it, are scanned instead of the whole. A match split by the cut at
// atLimit is whole in the longer scan, and one split by the cut at head lies past
// the shorter scan, so what the two have in common holds neither. That holds only
// for a match no longer than the margin between the cuts. A credential that only
// its own end shows, and whose word starts inside atLimit and runs past head, is
// dropped with the rest of its word. The text before that word is compared
// with both scans too, so a match crossing into the word, or one that only
// the cut at atLimit ends, drops as well.
// What is kept can still end inside a URL authority that only the shorter scan
// shows open, so withoutOpenURLAuthority reads the kept text too.
func keptByBothScans(value, head, atLimit string, sanitize func(string) string) string {
	kept := commonPrefix(sanitize(head), sanitize(atLimit))
	if start, open := unfinishedCredential(value, len(head)); open && start < len(atLimit) {
		return withoutOpenURLAuthority(commonPrefix(kept, sanitize(head[:start]))) + redactedValue
	}
	return withoutOpenURLAuthority(kept)
}

// unfinishedCredential reports where the word running past end starts, and
// whether it opens a credential that only its end shows: a URL's user info, which
// its `@` marks, or a JWT, which needs its second `.`. A URL in a query is read
// once decoded, so the word is looked at decoded too.
func unfinishedCredential(value string, end int) (start int, open bool) {
	if strings.IndexByte(wordEnds, value[end]) >= 0 {
		return 0, false
	}
	start = strings.LastIndexAny(value[:end], wordEnds) + 1
	word := value[start:end]
	if strings.Contains(word, jwtOpening) {
		return start, true
	}
	for _, text := range []string{word, string(percentDecode(word))} {
		if authority := strings.LastIndex(text, "//"); authority >= 0 && !strings.ContainsAny(text[authority+len("//"):], "/?#") {
			return start, true
		}
	}
	return start, false
}

// prefixRunes cuts value to at most limit characters.
func prefixRunes(value string, limit int) string {
	for i := range value {
		if limit == 0 {
			return value[:i]
		}
		limit--
	}
	return value
}

// truncateRunes is truncateUTF8 with a limit in characters.
func truncateRunes(value string, limit int) string {
	if len(prefixRunes(value, limit)) == len(value) {
		return strings.ToValidUTF8(value, "\uFFFD")
	}
	return strings.ToValidUTF8(prefixRunes(value, limit-len(truncationSuffix)), "\uFFFD") + truncationSuffix
}
