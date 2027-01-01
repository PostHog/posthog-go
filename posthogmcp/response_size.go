package posthogmcp

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// roundedResponseBytes is the step a size is rounded up to when the response
// itself is not captured. The exact size can give a short answer away.
const roundedResponseBytes = 1024

// toolResult holds the members of a tool result that matter to its size, as
// the JSON the result encodes to.
type toolResult struct {
	content           json.RawMessage
	structuredContent json.RawMessage
	resultType        json.RawMessage
}

// readToolResult encodes value once. A value that does not encode, or is not a
// JSON object, has no members.
func readToolResult(value any) toolResult {
	data, err := marshalJSONSafely(value)
	if err != nil {
		return toolResult{}
	}
	members := decodeRawObject(data)
	return toolResult{
		content:           members["content"],
		structuredContent: members["structuredContent"],
		resultType:        members["resultType"],
	}
}

func (r toolResult) isRound() bool {
	resultType, _ := decodeRawString(r.resultType)
	return resultType == resultTypeInputRequired
}

// size is the UTF-8 bytes of the result's content and structuredContent as
// compact JSON, or 0 when it has neither, so nothing to measure.
func (r toolResult) size() int {
	size := 0
	member := func(name string, value json.RawMessage) {
		// The quotes and the colon, and the brace or comma before the member.
		size += len(name) + len(`{"":`) + compactJSONBytes(value)
	}
	if bytes.HasPrefix(bytes.TrimSpace(r.content), []byte("[")) {
		member("content", r.content)
	}
	if r.structuredContent != nil && !bytes.Equal(r.structuredContent, []byte("null")) {
		member("structuredContent", r.structuredContent)
	}
	if size == 0 {
		return 0
	}
	return size + len("}")
}

func roundedUp(size int) int {
	return (size + roundedResponseBytes - 1) / roundedResponseBytes * roundedResponseBytes
}

// compactJSONBytes counts valid JSON without insignificant whitespace, and with
// only the escapes JSON requires. MCP SDKs encode content with json.Marshal,
// which writes "<" in six bytes, so the same text would otherwise be larger
// here than in PostHog's other SDKs.
func compactJSONBytes(data []byte) int {
	size := 0
	inString := false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c == '"':
			inString = !inString
			size++
		case !inString && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
		case c == '\\':
			consumed, encoded := escapeBytes(data[i:])
			i += consumed - 1
			size += encoded
		default:
			size++
		}
	}
	return size
}

var unicodeEscape = []byte(`\u`)

// escapeBytes reads the escape at the start of data and returns its length and
// the bytes its character needs.
func escapeBytes(data []byte) (consumed, encoded int) {
	if bytes.HasPrefix(data, []byte(`\/`)) {
		return 2, 1
	}
	if len(data) < 6 || !bytes.HasPrefix(data, unicodeEscape) {
		return 2, 2
	}
	char := hexRune(data[2:6])
	switch {
	case char == '"' || char == '\\' || char == '\b' || char == '\f' || char == '\n' || char == '\r' || char == '\t':
		return 6, 2
	case char < ' ':
		return 6, 6
	case utf16.IsSurrogate(char):
		low := data[6:]
		if len(low) >= 6 && bytes.HasPrefix(low, unicodeEscape) &&
			utf16.DecodeRune(char, hexRune(low[2:6])) != utf8.RuneError {
			return 12, 4
		}
		// Half a pair has no UTF-8 form, so it stays escaped.
		return 6, 6
	default:
		return 6, utf8.RuneLen(char)
	}
}

func hexRune(digits []byte) rune {
	value, _ := strconv.ParseUint(string(digits), 16, 16)
	return rune(value)
}
