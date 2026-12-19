package posthogmcpsdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const foldID = "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"

func TestFoldHandle(t *testing.T) {
	entry := `"conversation_id":"` + foldID + `"`
	for _, test := range []struct {
		name string
		text string
		want string
	}{
		{name: "an object gets the key before its closing brace", text: `{"items":[1,2]}`, want: `{"items":[1,2],` + entry + `}`},
		{name: "an empty object gets the key without a comma", text: `{}`, want: `{` + entry + `}`},
		{name: "an empty object keeps its whitespace", text: "{ \n}", want: "{" + entry + " \n}"},
		{name: "a large integer stays byte for byte", text: `{"id":12345678901234567890}`, want: `{"id":12345678901234567890,` + entry + `}`},
		{name: "the tool's formatting stays", text: "{\n  \"a\": 1.10\n}\n", want: "{\n  \"a\": 1.10," + entry + "\n}\n"},
		{name: "a nested conversation_id is the tool's data", text: `{"thread":{"conversation_id":"crm-42"}}`, want: `{"thread":{"conversation_id":"crm-42"},` + entry + `}`},
		{name: "a top-level conversation_id is not overwritten", text: `{"conversation_id":"crm-42"}`},
		{name: "an array is not an object", text: `[1,2]`},
		{name: "a JSON string is not an object", text: `"{}"`},
		{name: "plain text is not JSON", text: "Sunny, 22C"},
		{name: "invalid JSON is left alone", text: `{"a":1`},
		{name: "two JSON values are not one object", text: `{"a":1} {"b":2}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			folded, ok := foldHandle(test.text, foldID)
			if test.want == "" {
				assert.False(t, ok)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, test.want, folded)
			original, ok := unfoldHandle(folded, foldID)
			assert.True(t, ok, "a folded text unfolds")
			assert.Equal(t, test.text, original, "unfolding restores the tool's text")
		})
	}
}

func TestUnfoldHandleOnlyUndoesItsOwnFold(t *testing.T) {
	for _, text := range []string{
		"Sunny, 22C",
		`{"conversation_id":"crm-42"}`,
		`{"a":1,"conversation_id":"0190f0e8-7a6b-7c3d-9e4f-000000000000"}`,
		`{"conversation_id":"` + foldID + `","conversation_id":"` + foldID + `"}`,
	} {
		_, ok := unfoldHandle(text, foldID)
		assert.False(t, ok, text)
	}
}
