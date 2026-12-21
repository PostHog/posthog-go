package posthogmcpsdk

import (
	"encoding/json"
	"strings"
)

// foldHandle adds "conversation_id":"<handle>" to the JSON object text holds,
// as the MCP analytics spec asks of a result that is exactly one text block:
// clients that read only one text block, such as Gemini, would otherwise see
// only the appended handle block and lose the tool's output. It reports false
// when text is not one JSON object or already has a top-level conversation_id,
// which is the tool's data and keeps the appended block instead.
//
// The key is spliced in after the object's last value, so the rest of the text
// stays byte for byte: decoding and encoding again would round integers beyond
// float64 and change the tool's formatting.
func foldHandle(text, handle string) (string, bool) {
	if !strings.HasPrefix(strings.TrimLeft(text, jsonSpace), "{") || !json.Valid([]byte(text)) {
		return "", false
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &keys) != nil {
		return "", false
	}
	if _, owned := keys[conversationArgument]; owned {
		return "", false
	}
	closing := strings.LastIndexByte(text, '}')
	last := len(strings.TrimRight(text[:closing], jsonSpace))
	separator := ","
	if text[last-1] == '{' {
		separator = ""
	}
	return text[:last] + separator + handleEntry(handle) + text[last:], true
}

const jsonSpace = " \t\r\n"

func handleEntry(handle string) string {
	key, _ := json.Marshal(conversationArgument)
	value, _ := json.Marshal(handle)
	return string(key) + ":" + string(value)
}
