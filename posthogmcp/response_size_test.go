package posthogmcp

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func textResult(text string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
}

func withMember(result map[string]any, name string, value any) map[string]any {
	result[name] = value
	return result
}

// escapedBlock encodes the way the MCP SDKs' content types do, which escapes
// more than JSON requires.
type escapedBlock struct{ text string }

func (b escapedBlock) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"type": "text", "text": b.text})
}

// The sizes every PostHog MCP SDK reports for these results.
func TestResponseBytes(t *testing.T) {
	counted := map[string]any{"count": 3, "note": nil}
	login := map[string]any{"user": "ada", "password": "hunter2"}
	special := "a \"quoted\"\n<b>\u0001\u2028"
	for _, test := range []struct {
		name     string
		response any
		want     any
	}{
		{"text", textResult("Found 3 results"), 54},
		{"multibyte text", textResult("Olá 👋 世界"), 55},
		{"only required escapes", textResult(special), 65},
		{"only required escapes from a marshaler", map[string]any{"content": []any{escapedBlock{special}}}, 65},
		{"structured content with a null", withMember(textResult(`{"count":3,"note":null}`), "structuredContent", counted), 110},
		{"error result", withMember(textResult("record not found"), "isError", true), 55},
		{"media", map[string]any{"content": []any{map[string]any{
			"type": "image", "data": strings.Repeat("A", 20_000), "mimeType": "image/png",
		}}}, 20_063},
		{"empty content", map[string]any{"content": []any{}}, 14},
		{"_meta is not counted", withMember(textResult("Found 3 results"), "_meta", map[string]any{"trace": "abc"}), 54},
		{"before truncation", textResult(strings.Repeat("a", 2_000_000)), 2_000_039},
		{"before redaction", withMember(textResult(`{"user":"ada","password":"hunter2"}`), "structuredContent", login), 138},
		{"raw JSON with whitespace and escapes", json.RawMessage(
			`{ "content": [ { "type": "text", "text": "Ol\u00e1 \ud83d\udc4b \u4e16\u754c" } ] }`), 55},
		{"structured content alone", map[string]any{"structuredContent": map[string]any{"a": 1}}, 29},
		{"null structured content", withMember(textResult("Found 3 results"), "structuredContent", nil), 54},

		{"no response", nil, nil},
		{"not a tool result", map[string]any{"rows": []any{1, 2}}, nil},
		{"not an object", "plain text", nil},
		{"content that is not an array", map[string]any{"content": "text"}, nil},
		{"both members null", map[string]any{"content": nil, "structuredContent": nil}, nil},
		{"not serializable", withMember(textResult("ok"), "structuredContent", math.NaN()), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			captured := captureCall(t, ToolCall{Response: test.response}).Properties
			omitted := captureCall(t, ToolCall{Response: test.response, OmitResponse: true}).Properties

			assert.NotContains(t, omitted, propertyResponse)
			if test.want == nil {
				assert.NotContains(t, captured, propertyResponseBytes)
				assert.NotContains(t, omitted, propertyResponseBytes)
				return
			}
			assert.Equal(t, test.want, captured[propertyResponseBytes])
			assert.Equal(t, roundedUp(test.want.(int)), omitted[propertyResponseBytes])
		})
	}
}

func TestResponseBytesWithoutTheResponseAreRoundedUp(t *testing.T) {
	// A text result is 39 bytes around its text.
	for text, want := range map[int]int{15: 1024, 984: 1024, 985: 1024, 986: 2048, 2_000_000: 2_000_896} {
		properties := captureCall(t, ToolCall{Response: textResult(strings.Repeat("a", text)), OmitResponse: true}).Properties
		assert.Equal(t, want, properties[propertyResponseBytes], "%d bytes of text", text)
	}
}

func TestCompactJSONBytesCountsOnlyRequiredEscapes(t *testing.T) {
	for encoded, want := range map[string]int{
		`"\u003c\u0026\u003e"`:          len(`"<&>"`),
		`"\u2028\u2029"`:                len("\"\u2028\u2029\""),
		`"\/"`:                          len(`"/"`),
		`"\\u003c"`:                     len(`"\\u003c"`),
		`"\u0022\u005c\u000a\u0009"`:    len(`"\"\\\n\t"`),
		`"\u0001"`:                      len(`"\u0001"`),
		`"\ud83d\udc4b"`:                len(`"👋"`),
		`"\ud83d"`:                      len(`"\ud83d"`),
		`"\ud83d\u003c"`:                len(`"\ud83d<"`),
		"{ \"a b\" :\t[ 1 ,\n2 ] }\r\n": len(`{"a b":[1,2]}`),
	} {
		assert.Equal(t, want, compactJSONBytes([]byte(encoded)), encoded)
	}
}

func TestExceptionHasNoResponseBytes(t *testing.T) {
	client := &fakeEnqueueClient{}
	call := ToolCall{ToolName: "lookup", Error: errors.New("record not found"), Response: withMember(textResult("record not found"), "isError", true)}

	assert.NoError(t, New(client).CaptureToolCall(t.Context(), call))

	assert.Len(t, client.messages, 2)
	assert.Equal(t, 55, requireCapture(t, client.messages[0]).Properties[propertyResponseBytes])
	assert.NotContains(t, jsonOf(t, client.messages[1]), propertyResponseBytes)
}

func jsonOf(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	assert.NoError(t, err)
	return string(encoded)
}

func TestResponseBytesIsDroppedWithTheLastOptionalProperties(t *testing.T) {
	prepared, err := prepareToolCall(ToolCall{ToolName: "lookup", Response: textResult("ok")}, true)
	assert.NoError(t, err)
	base := prepared.baseProperties()

	assert.Contains(t, prepared.captureAt(base, requiredOnly).Properties, propertyResponseBytes)
	last := captureStages[len(captureStages)-1]
	assert.NotContains(t, prepared.captureAt(base, last).Properties, propertyResponseBytes)
}
