package posthogmcp

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

// Keys are built from pieces so no secret literal lives in source, where a secret
// scanner would report it.
func fakePrivateKey(kind string) string {
	return pemLine("BEGIN", kind) + "\nnot-a-key\n" + pemLine("END", kind)
}

func pemLine(edge, kind string) string {
	return "-----" + edge + " " + kind + "PRIVATE " + "KEY-----"
}

func TestBoundedName(t *testing.T) {
	openAI := "sk-" + "proj-Ab1Cd2Ef3Gh4Ij5Kl6Mn7"
	gitHub := "ghp_" + "16C7e42F292c6912E7710c838347Ae178B4a"
	jwt := "eyJ" + "hbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N"
	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{"empty", "", ""},
		{"a method", "sampling/createMessage", "sampling/createMessage"},
		{"a name the entropy detector would take", "Get_Organization_Memberships", "Get_Organization_Memberships"},
		{"a name that holds sk- in a word", "task-confirm-delete-production-database", "task-confirm-delete-production-database"},
		{"an OpenAI key", openAI, "[redacted]"},
		{"an OpenAI key in a method", "vendor/" + openAI, "vendor/[redacted]"},
		{"an OpenAI key after an encoded character", "a%3D" + openAI, "a%3D[redacted]"},
		{"an OpenAI key after an escape", `a\n` + openAI, `a\n[redacted]`},
		{"a key after a word that holds sk-", "task-confirm-delete-production-database " + openAI, "task-confirm-delete-production-database [redacted]"},
		{"a GitHub key next to a name", "repo_" + gitHub, "repo_[redacted]"},
		{"a JWT", "auth " + jwt, "auth [redacted]"},
		{"a PostHog token", "phc_AbCdEfGhIjKlMnOpQrStUvWx", "[redacted]"},
		{"a URL password", "https://svc:hunter2@host/a", "https://%5Bredacted%5D@host/a"},
		{"a JSON member", `{"password": "hunter2"}`, `{"password": "[redacted]"}`},
		{"a private key", fakePrivateKey(""), "[redacted]"},
		{"256 characters", strings.Repeat("字", 256), strings.Repeat("字", 256)},
		{"257 characters", strings.Repeat("字", 257), strings.Repeat("字", 253) + "..."},
		{"a long name", strings.Repeat("k", 5_000), strings.Repeat("k", 253) + "..."},
		{"a key split by the cut", strings.Repeat("k", 250) + " " + openAI + strings.Repeat(" k", 2_000), strings.Repeat("k", 250) + " ..."},
		{"a URL password whose end is out of reach", "https://hunter2" + strings.Repeat("p", 5_000) + "@host", "[redacted]..."},
		{"a scheme-relative URL password whose end is out of reach", "//hunter2" + strings.Repeat("p", 5_000) + "@host", "[redacted]..."},
		{"an encoded URL password whose end is out of reach", "a?u=https%3A%2F%2Fhunter2" + strings.Repeat("p", 5_000) + "%40host", "[redacted]..."},
		{"a JWT whose end is out of reach", "auth eyJhbGci" + strings.Repeat("x", 5_000), "auth [redacted]..."},
		{"a long URL with a path", "https://host/" + strings.Repeat("a", 5_000), "https://host/" + strings.Repeat("a", 240) + "..."},
		{"base64", strings.Repeat("QUJD", 5_000), "[binary data redacted - not supported by PostHog MCP analytics]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := boundedName(test.value)
			assert.Equal(t, test.want, got)
			assert.LessOrEqual(t, utf8.RuneCountInString(got), 256)
		})
	}
}

// The cost of masking follows the limit, not the text. Reading all 32 megabytes
// takes seconds, and the first characters take milliseconds.
func TestMaskingARoundStaysCheap(t *testing.T) {
	const size = 32 << 20
	for name, start := range map[string]string{
		"words":           "word ",
		"one word":        "k",
		"email starts":    "a@",
		"key starts":      "task-sk-",
		"URL starts":      "http://u:p",
		"card numbers":    "4111 ",
		"JSON members":    `"password":`,
		"equals signs":    "=",
		"private keys":    pemLine("BEGIN", ""),
		"wide characters": "字",
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Repeat(start, size/len(start))

			started := time.Now()
			boundedName(text)
			boundedMessage(text)

			assert.Less(t, time.Since(started), time.Second)
		})
	}
}

func TestARoundReadsOnlyTheFirstEntriesOfAMap(t *testing.T) {
	responses := map[string]any{}
	for i := 0; i < 150; i++ {
		responses[fmt.Sprintf("%03d", i)] = map[string]any{"action": "accept"}
	}
	for i := 100; i < 150; i++ {
		responses[fmt.Sprintf("%03d", i)] = panicOnEncode{t}
	}
	assert.Len(t, captureCall(t, ToolCall{InputResponses: responses}).Properties["$mcp_input_responses"], 100)

	large := map[string]any{}
	for i := 0; i < 36; i++ {
		large[fmt.Sprintf("%03d", i)] = map[string]any{"action": "accept", "content": strings.Repeat("x", 1<<20)}
	}
	assert.Len(t, captureCall(t, ToolCall{InputResponses: large}).Properties["$mcp_input_responses"], 36, "no limit on the answers' total size")
}

type panicOnEncode struct{ t *testing.T }

func (p panicOnEncode) MarshalJSON() ([]byte, error) {
	p.t.Error("an entry past the limit was encoded")
	return []byte("{}"), nil
}

// Dropping the word that opens an unfinished credential must not keep half of
// an identifier that ends inside that word.
func TestBoundedMessageNeverKeepsPartOfAnIdentifierBeforeAnUnfinishedCredential(t *testing.T) {
	for _, test := range []struct {
		name, message string
	}{
		{"card glued to a url", "4111 1111 1111 1111.https://u:" + strings.Repeat("x", 3_100) + "@h/"},
		{"card glued to a jwt", "4111 1111 1111 1111.eyJhbGciOiJIUzI1NiJ9.0" + strings.Repeat("A", 3_100) + ".signature1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.NotContains(t, boundedMessage(test.message), "4111 1111 1111")
		})
	}
}
