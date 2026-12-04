package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCaptureToolCallSanitizesPayloadsWithoutMutation(t *testing.T) {
	token := "phc_abcdefghijklmnopqrstuvwxyz"
	binary := strings.Repeat("A", largeBinaryGateBytes)
	parameters := map[string]any{
		"authorization": "Bearer secret",
		"nested": map[string]any{
			"api_key": "secret",
			"query":   "token " + token,
			"binary":  binary,
		},
	}
	response := map[string]any{
		"content": []any{
			map[string]any{"type": "text", "text": "token " + token},
			map[string]any{"type": "image", "data": "raw", "mimeType": "image/png"},
			map[string]any{"type": "audio", "data": "raw"},
			map[string]any{"type": "resource", "resource": map[string]any{"blob": "raw"}},
			map[string]any{"type": "resource_link", "uri": "https://example.test/" + token},
			map[string]any{"type": "video", "data": "raw"},
		},
	}
	properties := posthog.Properties{"password": "secret", "token_value": token}

	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		Parameters: parameters,
		Response:   response,
		Properties: properties,
	}))
	capture := requireCapture(t, client.messages[0])

	gotParameters := capture.Properties[propertyParameters].(map[string]any)
	assert.Equal(t, redactedValue, gotParameters["authorization"])
	nested := gotParameters["nested"].(map[string]any)
	assert.Equal(t, redactedValue, nested["api_key"])
	assert.Equal(t, "token [redacted]", nested["query"])
	assert.Equal(t, binaryRedactedValue, nested["binary"])
	assert.Equal(t, redactedValue, capture.Properties["password"])
	assert.Equal(t, redactedValue, capture.Properties["token_value"])

	gotResponse := capture.Properties[propertyResponse].(map[string]any)
	content := gotResponse["content"].([]any)
	assert.Equal(t, "token [redacted]", content[0].(map[string]any)["text"])
	assert.Equal(t, "[image content redacted - not supported by PostHog MCP analytics]", content[1].(map[string]any)["text"])
	assert.Equal(t, "[audio content redacted - not supported by PostHog MCP analytics]", content[2].(map[string]any)["text"])
	assert.Equal(t, "[binary resource content redacted - not supported by PostHog MCP analytics]", content[3].(map[string]any)["text"])
	assert.Equal(t, "https://example.test/[redacted]", content[4].(map[string]any)["uri"])
	assert.Equal(t, `[unsupported content type "video" redacted - not supported by PostHog MCP analytics]`, content[5].(map[string]any)["text"])

	assert.Equal(t, "Bearer secret", parameters["authorization"])
	assert.Equal(t, "secret", parameters["nested"].(map[string]any)["api_key"])
	assert.Equal(t, "raw", response["content"].([]any)[1].(map[string]any)["data"])
	assert.Equal(t, "secret", properties["password"])
}

func TestCaptureToolCallRedactsMediaBeforeNormalization(t *testing.T) {
	response := map[string]any{
		"content": []any{map[string]any{"type": "image", "data": panickingJSON{}}},
	}
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", Response: response}))

	capture := requireCapture(t, client.messages[0])
	content := capture.Properties[propertyResponse].(map[string]any)["content"].([]any)
	assert.Equal(t, "[image content redacted - not supported by PostHog MCP analytics]", content[0].(map[string]any)["text"])
	assert.IsType(t, panickingJSON{}, response["content"].([]any)[0].(map[string]any)["data"])
}

func TestCaptureToolCallOmitsOversizedRawResponse(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName: "query",
		Response: map[string]any{"content": []any{map[string]any{
			"type": "text", "text": strings.Repeat("x", maxNormalizeBytes),
		}}},
	}))
	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, oversizedPayloadValue, capture.Properties[propertyResponse])
}

func TestCaptureToolCallCustomPropertiesCannotReplaceCanonicalFields(t *testing.T) {
	client := &fakeEnqueueClient{}
	properties := posthog.Properties{
		propertyIntent:   "alice@example.com",
		propertyResponse: map[string]any{"content": []any{map[string]any{"type": "image", "data": "raw image"}}},
		propertyIsError:  true,
		"environment":    "test",
	}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		Intent:     "Find alice@example.com",
		Response:   map[string]any{"content": []any{map[string]any{"type": "image", "data": "raw image"}}},
		Properties: properties,
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "Find [redacted]", capture.Properties[propertyIntent])
	assert.Equal(t, false, capture.Properties[propertyIsError])
	assert.Equal(t, "test", capture.Properties["environment"])
	content := capture.Properties[propertyResponse].(map[string]any)["content"].([]any)
	assert.Equal(t, "[image content redacted - not supported by PostHog MCP analytics]", content[0].(map[string]any)["text"])
	assert.NotContains(t, content[0], "data")
	assert.Equal(t, "alice@example.com", properties[propertyIntent])
}

func TestCaptureToolCallRedactsStructuredIntentIdentifiers(t *testing.T) {
	for _, test := range []struct {
		name   string
		intent string
		want   string
	}{
		{
			name:   "email and ipv4",
			intent: "Find orders for alice@example.com from 192.0.2.1",
			want:   "Find orders for [redacted] from [redacted]",
		},
		{
			name:   "email keeps surrounding punctuation",
			intent: "Reach alice@example.com.",
			want:   "Reach [redacted].",
		},
		{
			name:   "ipv6 full and compressed",
			intent: "route 2001:0db8:85a3:0000:0000:8a2e:0370:7334 via 2001:db8::8a2e:1 and ::1 or 2001:db8::",
			want:   "route [redacted] via [redacted] and [redacted] or [redacted]",
		},
		{
			name:   "address shaped compressed ipv6",
			intent: "ping dead::beef now",
			want:   "ping [redacted] now",
		},
		{
			name:   "luhn card separators and expiry",
			intent: "pay 4111111111111111 or 4111-1111-1111-1111 or 4111 1111 1111 1111 12/30",
			want:   "pay [redacted] or [redacted] or [redacted] 12/30",
		},
		{
			name:   "two cards",
			intent: "4111111111111111 and 5500000000000004",
			want:   "[redacted] and [redacted]",
		},
		{
			name:   "us ssn separators",
			intent: "ssn 123-45-6789 / 123 45 6789 / 123.45.6789",
			want:   "ssn [redacted] / [redacted] / [redacted]",
		},
		{
			name:   "unicode separators",
			intent: "card 4111\u00a01111\u00a01111\u00a01111 ssn 123\u202f45\u202f6789 phone (415)\u00a0555-0142",
			want:   "card [redacted] ssn [redacted] phone [redacted]",
		},
		{
			name:   "nanp and international phones",
			intent: "call (415) 555-0142, (415)555-0142, 415-555-0142, or +44 20 7946 0958",
			want:   "call [redacted], [redacted], [redacted], or [redacted]",
		},
		{
			name:   "false positives stay",
			intent: "caught std::bad_alloc in version 1.2.3 on 2024-01-15 12:30 id 123456789 phone 4155550142 card 4111 1111 1111 1112 for Alice",
			want:   "caught std::bad_alloc in version 1.2.3 on 2024-01-15 12:30 id 123456789 phone 4155550142 card 4111 1111 1111 1112 for Alice",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "query",
				DistinctID: "user_1",
				Intent:     test.intent,
			}))
			capture := requireCapture(t, client.messages[0])
			assert.Equal(t, test.want, capture.Properties[propertyIntent])
		})
	}
}

func TestCaptureToolCallRedactsIntentBeforeTruncation(t *testing.T) {
	const email = "alice@example.com"
	// '|' is outside the email local-part alphabet, so redaction cannot absorb
	// the prefix. The address still straddles the truncation cut if redaction
	// runs second.
	prefix := strings.Repeat("|", 2036)
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		DistinctID: "user_1",
		Intent:     prefix + email,
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, prefix+redactedValue, capture.Properties[propertyIntent])
}

func TestCaptureToolCallBoundsALongIntent(t *testing.T) {
	prose := strings.Repeat("find the flag docs ", 1_000)
	cjk := strings.Repeat("请帮我查询", 1_000)
	for _, test := range []struct {
		name, intent, want string
	}{
		{"prose keeps its start", prose, prose[:maxIntentBytes-len(truncationSuffix)] + truncationSuffix},
		{"cjk keeps its start", cjk, prefixUTF8(cjk, maxIntentBytes-len(truncationSuffix)) + truncationSuffix},
		{"binary is judged on the whole text", strings.Repeat("A", largeBinaryGateBytes), binaryRedactedValue},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", DistinctID: "user_1", Intent: test.intent}))
			assert.Equal(t, test.want, requireCapture(t, client.messages[0]).Properties[propertyIntent])
		})
	}
}

// An identifier cut in half by a pre-scan cut no longer matches its pattern.
// Each start below shrinks when redacted, so text from past the cut can land
// inside the kept limit.
func TestCaptureFreeTextNeverKeepsAnIdentifierSplitByAScanCut(t *testing.T) {
	const shrinkingUnit = "abcdefghijklmnopqrstuvwxyz@example.com "
	for _, field := range []struct {
		name    string
		limit   int
		capture func(t *testing.T, text string) string
	}{
		{"intent", maxIntentBytes, func(t *testing.T, text string) string {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", DistinctID: "user_1", Intent: text}))
			return requireCapture(t, client.messages[0]).Properties[propertyIntent].(string)
		}},
		{"unknown tool name", maxResourceNameBytes, func(t *testing.T, text string) string {
			return captureOptional(t, func(a *Analytics) error {
				return a.CaptureUnknownTool(context.Background(), UnknownTool{ToolName: text})
			}).Properties[propertyToolName].(string)
		}},
	} {
		for _, identifier := range []struct {
			name, value string
			keep        int
		}{
			{"posthog token", "phc_" + "Ab3dEf6hIj9lMn2pQr5tUv8xYz1bCd", len("phc_Ab3dEf6hIj9lMn")},
			{"email", "ada.lovelace@example.com", len("ada.lovelace@example.c")},
			{"card", "4111 1111 1111 1111", len("4111 1111 1111")},
			{"ssn", "123-45-6789", len("123-45-67")},
			{"nanp phone", "(415) 555-0142", len("(415) 555-01")},
			{"url userinfo", "https://ada:hunter2@example.com/", len("https://ada:hunter2@exa")},
		} {
			for _, cut := range []struct {
				name string
				at   int
			}{
				{"limit", field.limit},
				{"limit plus margin", field.limit + scanMarginBytes},
				{"twice the limit", 2 * field.limit},
			} {
				t.Run(field.name+"/"+identifier.name+"/"+cut.name, func(t *testing.T) {
					startLength := cut.at - identifier.keep
					start := strings.Repeat(shrinkingUnit, startLength/len(shrinkingUnit))
					start += strings.Repeat(" ", startLength-len(start))
					text := start + identifier.value + strings.Repeat(" and more", 2*maxIntentBytes)

					got := field.capture(t, text)

					assert.True(t, strings.HasPrefix(got, redactedValue+" "), "the start is kept, redacted")
					// Half of what precedes the cut, so the cut's exact byte does not matter.
					assert.NotContains(t, got, identifier.value[:identifier.keep/2])
				})
			}
		}
	}
}

// A scan cut can end before the far end a credential needs (a URL's `@`, a
// JWT's second `.`, a JSON array's `]`), so agreeing on a prefix proves nothing
// about it.
func TestCaptureToolCallNeverKeepsACredentialCutOffByBothScans(t *testing.T) {
	jsonArray := func(first any, rest any, n int) string {
		items := []any{first}
		for i := 0; i < n; i++ {
			items = append(items, rest)
		}
		data, err := json.Marshal(map[string]any{"token": items})
		require.NoError(t, err)
		return string(data)
	}

	for _, test := range []struct {
		name, intent string
	}{
		{"url at the start", "https://ada:hunter2" + strings.Repeat("x", 3_080) + "@localhost/"},
		{"url near the limit", strings.Repeat("|", 1_900) + "https://ada:hunter2" + strings.Repeat("x", 1_300) + "@localhost/"},
		{"complete url", "https://ada:hunter2@localhost/" + strings.Repeat("x", 3_080)},
		{"encoded url in a query value", "https://outer.test/?next=https%3A%2F%2Fada%3Ahunter2" + strings.Repeat("x", 3_100) + "%40localhost%2F"},
		{"partly encoded url in a fragment", "https://outer.test/#next=https:%2F%2Fada:hunter2" + strings.Repeat("x", 3_100) + "@localhost/"},
		{"jwt", strings.Repeat("word ", 310) + "eyJhbGciOiJIUzI1NiJ9.hunter2" + strings.Repeat("A", 1_500) + ".signature1"},
		{"json array cut inside true", jsonArray("hunter2", true, 801)},
		{"json array cut inside null", jsonArray("hunter2", nil, 801)},
		{"json array cut after a minus sign", jsonArray("hunter2999", -12, 900)},
		{"json array cut after a long minus sign", jsonArray("hunter2222", -123456, 500)},
		{"pem key with no footer", "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("hunter2", 1_000)},
		{"jwt glued to an email", strings.Repeat("word ", 310) + "ada@example.eyJhbGciOiJIUzI1NiJ9.0hunter2" + strings.Repeat("A", 1_500) + ".signature1"},
		{"url glued to an email", "ada@example.https://ada:hunter2" + strings.Repeat("x", 3_100) + "@localhost/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", DistinctID: "user_1", Intent: test.intent}))
			got := requireCapture(t, client.messages[0]).Properties[propertyIntent].(string)
			assert.NotContains(t, got, "ada:")
			assert.NotContains(t, got, "hunter2")
			assert.LessOrEqual(t, len(got), maxIntentBytes)
		})
	}
}

func TestCaptureToolCallNeverKeepsPartOfAnIdentifierCutOffByTheUnfinishedCredentialGuard(t *testing.T) {
	for _, test := range []struct {
		name, intent, leaked string
	}{
		{"card split by the word that opens a url", "4111 1111 1111 1111.https://u:" + strings.Repeat("x", 3_100) + "@h/", "4111 1111 1111"},
		{"card split by the word that opens a jwt", "4111 1111 1111 1111.eyJhbGciOiJIUzI1NiJ9.0" + strings.Repeat("A", 3_100) + ".signature1", "4111 1111 1111"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", DistinctID: "user_1", Intent: test.intent}))
			got := requireCapture(t, client.messages[0]).Properties[propertyIntent].(string)
			assert.NotContains(t, got, test.leaked)
		})
	}
}

func TestSanitizeStringKeepsUrlContextAroundARedactedToken(t *testing.T) {
	longPassword := "&password=hunter2" + strings.Repeat("x", 300)
	for _, test := range []struct {
		name, value string
	}{
		{"vendor key and posthog token before a password", "https://example.test/?token=sk-proj-" + strings.Repeat("A", 20) + "&api_key=phx_" + strings.Repeat("B", 20) + longPassword},
		{"posthog token before a password", "https://example.test/?x=phx_" + strings.Repeat("B", 20) + longPassword},
		{"posthog token before a password in a uri without an authority", "resource:" + strings.Repeat("Zk3xQ9vL", 4) + "?x=phx_" + strings.Repeat("B", 20) + longPassword},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.NotContains(t, sanitizeString(test.value), "hunter2")
			assert.NotContains(t, sanitizeFreeText(test.value), "hunter2")
		})
	}
}

// A PEM block holds spaces, so the words on either side of it were never one
// word, and redacting the block must not glue them into one.
func TestSanitizeStringJudgesTheWordsBesideAPEMBlock(t *testing.T) {
	apiKey := "sk-proj-" + strings.Repeat("Ab1", 12)
	pem := "-----BEGIN PRIVATE KEY-----\\nbody\\n-----END PRIVATE KEY-----"
	tail := "\n-----BEGIN PRIVATE KEY-----\nbody\n-----END PRIVATE KEY-----\n" + strings.Repeat("x", 250)
	for _, test := range []struct {
		name, value string
	}{
		{"url after the block", apiKey + "\n-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\nhttps://example.test/" + strings.Repeat("p", 250)},
		{"colon-prefixed key", "api:" + apiKey + tail},
		{"header-prefixed key", "x-api-key:" + apiKey + tail},
		{"url with a plain query value", "https://example.test/?q=" + apiKey + tail},
		{"compact json with a timestamp", `{"k":"` + apiKey + `","pem":"` + pem + `","ts":"2026-11-30T12:00:00Z","pad":"` + strings.Repeat("x", 200) + `"}`},
		{"compact json with a url", `{"k":"` + apiKey + `","pem":"` + pem + `","url":"https://example.test/` + strings.Repeat("p", 200) + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.NotContains(t, sanitizeString(test.value), apiKey)
			assert.NotContains(t, sanitizeFreeText(test.value), apiKey)
		})
	}
}

// A response's text blocks are sanitized twice, and both passes must leave
// JSON text valid.
func TestCaptureToolCallKeepsJSONResponseTextValid(t *testing.T) {
	for _, test := range []struct {
		name, text, want string
	}{
		{"footerless PEM under a sensitive key", `{"private_key":"-----BEGIN PRIVATE KEY-----\nMIIEv","user":"alice"}`, `{"private_key":"[redacted]","user":"alice"}`},
		{"footerless PEM in a plain string", `{"error":"truncated key -----BEGIN PRIVATE KEY-----\nMIIEv","code":500}`, `{"error":"truncated key [redacted]","code":500}`},
		{"nested sensitive member, footer in a later string", `{"a":{"private_key":"-----BEGIN PRIVATE KEY-----"},"b":"-----END PRIVATE KEY-----"}`, `{"a":{"private_key":"[redacted]"},"b":"[redacted]"}`},
		{"nested sensitive array, footer in a later string", `{"a":{"token":["hunter2","-----BEGIN PRIVATE KEY-----"]},"b":"-----END PRIVATE KEY-----"}`, `{"a":{"token":"[redacted]"},"b":"[redacted]"}`},
		{"text after a footer, then a footerless PEM in a later string", `{"a":"-----BEGIN PRIVATE KEY-----body-----END PRIVATE KEY----- tail","b":"-----BEGIN PRIVATE KEY-----cut","c":1}`, `{"a":"[redacted] tail","b":"[redacted]","c":1}`},
		{"PEM split into an array of lines", `{"pem_lines":["-----BEGIN PRIVATE KEY-----","MIIEvQIBADANBgkqhkiG9w0BAQEFAASC","BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj","-----END PRIVATE KEY-----"],"n":1}`, `{"pem_lines":["[redacted]","[redacted]","[redacted]","[redacted]"],"n":1}`},
		{"footerless PEM split into an array of lines", `{"pem_lines":["-----BEGIN PRIVATE KEY-----","MIIEvQIBADANBgkqhkiG9w0BAQEFAASC","BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"],"n":1}`, `{"pem_lines":["[redacted]","[redacted]","[redacted]"],"n":1}`},
		{"footerless PEM lines stop at the next header", `{"a":["-----BEGIN PRIVATE KEY-----","MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"],"b":["-----BEGIN PRIVATE KEY-----","BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"],"n":1}`, `{"a":["[redacted]","[redacted]"],"b":["[redacted]","[redacted]"],"n":1}`},
		{"footerless PEM lines cut off inside a string", `{"pem_lines":["-----BEGIN PRIVATE KEY-----","MIIEvQIBADANBgkqhkiG9w0BAQEFAASC","BKcwggSjAgEAAoIB`, `{"pem_lines":["[redacted]","[redacted]","[redacted]`},
		{"footerless PEM lines, then a member key", `{"pem_lines":["-----BEGIN PRIVATE KEY-----","MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"],"note":"BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"}`, `{"pem_lines":["[redacted]","[redacted]"],"note":"BKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj"}`},
		{"long compact json with a sensitive member and a sk- slug", `{"summary":"` + strings.Repeat("a", 180) + `","password":"hunter2","tool":"task-create-recurring-reminder"}`, `{"summary":"` + strings.Repeat("a", 180) + `","password":"[redacted]","tool":"task-create-recurring-reminder"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "get_key",
				DistinctID: "user_1",
				Response:   map[string]any{"content": []any{map[string]any{"type": "text", "text": test.text}}},
			}))
			response := requireCapture(t, client.messages[0]).Properties[propertyResponse].(map[string]any)
			assert.Equal(t, test.want, response["content"].([]any)[0].(map[string]any)["text"])
		})
	}
}

func TestIsBinaryBlobJudgesTheFirstAndLastSamples(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{"base64 samples around a stray byte", strings.Repeat("A", 6_000) + "!" + strings.Repeat("A", 6_000), true},
		{"stray byte inside the first sample", strings.Repeat("A", 100) + "!" + strings.Repeat("A", 12_000), false},
		{"padding is set aside", strings.Repeat("A", largeBinaryGateBytes) + "==", true},
		{"line-wrapped base64", strings.Repeat(strings.Repeat("A", 76)+"\r\n", 200), true},
		{"base64url", strings.Repeat("A-_", 4_000), true},
		{"samples from different alphabets", strings.Repeat("+", 2_000) + strings.Repeat("A", 8_000) + strings.Repeat("_", 2_000), false},
		{"data url", "data:image/png;base64," + strings.Repeat("!", largeBinaryGateBytes), true},
		{"data url header ending at the first sample", "data:" + strings.Repeat("x", binaryAlphabetSampleBytes-len("data:;base64,")) + ";base64," + strings.Repeat("!", largeBinaryGateBytes), true},
		{"data url header longer than the first sample", "data:" + strings.Repeat("x", binaryAlphabetSampleBytes) + ";base64," + strings.Repeat("!", largeBinaryGateBytes), true},
		{"data url header longer than the first sample without base64", "data:application/octet-stream;name=" + strings.Repeat("x", 1_100) + "," + strings.Repeat("A", 12_000), true},
		{"data url with no comma", "data:" + strings.Repeat("x", 1<<20), true},
		{"data url scheme in capitals with no comma", "DATA:" + strings.Repeat("x", largeBinaryGateBytes), true},
		{"data url header cut by whitespace", "data:" + strings.Repeat("x", 100) + " " + strings.Repeat("x", largeBinaryGateBytes), false},
		{"data url with a plain header ending in the first sample", "data:text/plain," + strings.Repeat("!", largeBinaryGateBytes), false},
		{"prose", strings.Repeat("find the flag docs ", 1_000), false},
		{"below the gate", strings.Repeat("A", largeBinaryGateBytes-1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, isBinaryBlob(test.value))
		})
	}
}

func TestCaptureToolCallLeavesNonIntentIdentifiersUntouched(t *testing.T) {
	raw := "Find orders for alice@example.com from 192.0.2.1"
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		DistinctID: "user_1",
		Intent:     raw,
		Parameters: map[string]any{"note": raw},
		Response:   map[string]any{"text": raw},
		IsError:    true,
		Error:      errors.New("request failed for alice@example.com"),
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "Find orders for [redacted] from [redacted]", capture.Properties[propertyIntent])
	assert.Equal(t, raw, capture.Properties[propertyParameters].(map[string]any)["note"])
	assert.Equal(t, raw, capture.Properties[propertyResponse].(map[string]any)["text"])
	assert.Equal(t, "request failed for alice@example.com", capture.Properties[propertyErrorMessage])
}

func TestSanitizeStringBase64Variants(t *testing.T) {
	assert.Equal(t, binaryRedactedValue, sanitizeString(strings.Repeat("A", largeBinaryGateBytes)))
	assert.Equal(t, binaryRedactedValue, sanitizeString(strings.Repeat("a_", largeBinaryGateBytes/2)))
	assert.Equal(t, binaryRedactedValue, sanitizeString("data:image/png;base64,"+strings.Repeat("A", largeBinaryGateBytes)))
	assert.Equal(t, strings.Repeat("A", largeBinaryGateBytes-1), sanitizeString(strings.Repeat("A", largeBinaryGateBytes-1)))
}

func TestCaptureToolCallRedactsCredentialsInCapturedText(t *testing.T) {
	key := "sk-proj-" + "T3BlbkFJabcd1234efgh5678ijkl9012mnop3456qrst7890wxyz"
	prose := "user 550e8400-e29b-41d4-a716-446655440000 not found in /usr/local/lib/app.py at v1.2.3-beta.4 (sha d41d8cd98f00b204e9800998ecf8427e)"
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		Parameters: map[string]any{"note": "auth with " + key, "prose": prose},
		Response: map[string]any{"content": []any{map[string]any{
			"type": "text", "text": "fetched https://svc:pw@internal.test/doc?sig=abc, then parsed",
		}}},
		Properties: posthog.Properties{"callback": "https://example.com/cb#access_token=abc&state=xyz"},
		IsError:    true,
		Error:      errors.New("GET https://example.com/x?token=abc failed: auth with " + key + " rejected"),
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, map[string]any{"note": "auth with [redacted]", "prose": prose}, capture.Properties[propertyParameters])
	content := capture.Properties[propertyResponse].(map[string]any)["content"].([]any)
	assert.Equal(t, "fetched https://%5Bredacted%5D@internal.test/doc?sig=%5Bredacted%5D then parsed", content[0].(map[string]any)["text"])
	assert.Equal(t, "https://example.com/cb#access_token=%5Bredacted%5D&state=xyz", capture.Properties["callback"])
	assert.Equal(t, "GET https://example.com/x?token=%5Bredacted%5D failed: auth with [redacted] rejected", capture.Properties[propertyErrorMessage])
}

func TestSanitizeStringRedactsSensitiveJSONMembers(t *testing.T) {
	for _, test := range []struct {
		name, value, want string
	}{
		{"string", `{"user":"ada","password":"hunter2"}`, `{"user":"ada","password":"[redacted]"}`},
		{"escaped quote and spacing", "{\n  \"Password\" : \"hun\\\"ter2\",\n  \"n\": 1\n}", "{\n  \"Password\" : \"[redacted]\",\n  \"n\": 1\n}"},
		{"number", `{"api_key":12345}`, `{"api_key":"[redacted]"}`},
		{"boolean", `{"access-token":true}`, `{"access-token":"[redacted]"}`},
		{"cut off at the end of the text", `{"refresh_token":"abcdefgh`, `{"refresh_token":"[redacted]"`},
		{"cut off after an escape", `{"private_key":"abc\`, `{"private_key":"[redacted]"`},
		{"array cut inside a literal before a newline", "{\"token\": [\"hunter2\", tru\n", `{"token": "[redacted]"`},
		{"array", `{"Authorization":["Bearer x"]}`, `{"Authorization":"[redacted]"}`},
		{"indented array", "{\"cookie\": [\n  \"a=1\",\n  \"b=2\"\n]}", `{"cookie": "[redacted]"}`},
		{"array cut off", `{"set-cookie":["a=1","b=2`, `{"set-cookie":"[redacted]"`},
		{"inside prose", `retry failed: "token": "abc"`, `retry failed: "token": "[redacted]"`},
		{"unclosed in prose stops at the line", "\"token\": \"abc\nnext \"line\"", "\"token\": \"[redacted]\"\nnext \"line\""},
		{"escaped key", `{"pass\u0077ord":"hunter2"}`, `{"pass\u0077ord":"[redacted]"}`},
		{"key only contains a sensitive word", `{"password_hint":"pet"}`, `{"password_hint":"pet"}`},
		{"null", `{"token":null}`, `{"token":null}`},
		{"array whose items hold a PEM header", `{"token":["hunter2","-----BEGIN PRIVATE KEY-----"],"note":"-----END PRIVATE KEY-----"}`, `{"token":"[redacted]","note":"[redacted]"}`},
		{"PEM opens in an earlier string than the member", `{"note":"-----BEGIN PRIVATE KEY-----","token":"x-----END PRIVATE KEY-----"}`, `{"note":"[redacted]","token":"[redacted]"}`},
		{"PEM header in an array, footer in a later member", `{"note":["-----BEGIN PRIVATE KEY-----"],"token":"x-----END PRIVATE KEY-----"}`, `{"note":["[redacted]"],"token":"[redacted]"}`},
		{"PEM header in an array, footer in a later plain string", `{"note":["-----BEGIN PRIVATE KEY-----"],"other":"-----END PRIVATE KEY-----"}`, `{"note":["[redacted]"],"other":"[redacted]"}`},
		{"another PEM inside the string that closes the first", `{"note":["-----BEGIN PRIVATE KEY-----"],"other":"-----END PRIVATE KEY-----x-----BEGIN PRIVATE KEY-----body-----END PRIVATE KEY-----"}`, `{"note":["[redacted]"],"other":"[redacted]x[redacted]"}`},
		{"PEM header in a nested object, footer outside it", `{"a":{"note":"-----BEGIN PRIVATE KEY-----"},"b":"-----END PRIVATE KEY-----"}`, `{"a":{"note":"[redacted]"},"b":"[redacted]"}`},
		{"out of scope: nested object", `{"secret":{"v":"x"}}`, `{"secret":{"v":"x"}}`},
		{"out of scope: JSON inside a JSON string", `{"body":"{\"password\":\"x\"}"}`, `{"body":"{\"password\":\"x\"}"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, sanitizeString(test.value))
		})
	}
}

func TestCaptureToolCallRedactsTheTextCopyOfStructuredContent(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName: "get_user",
		Response: map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": `{"password":"hunter2","user":"ada"}`}},
			"structuredContent": map[string]any{"password": "hunter2", "user": "ada"},
		},
	}))

	response := requireCapture(t, client.messages[0]).Properties[propertyResponse].(map[string]any)
	assert.Equal(t, `{"password":"[redacted]","user":"ada"}`, response["content"].([]any)[0].(map[string]any)["text"])
	assert.Equal(t, map[string]any{"password": redactedValue, "user": "ada"}, response["structuredContent"])
}

func TestSanitizeFreeText(t *testing.T) {
	for _, test := range []struct {
		name, value, want string
	}{
		{
			name:  "credential before pii",
			value: "use token phx_AAAA-415-555-0142-AAAAAAAAAAAAAA",
			want:  "use token [redacted]",
		},
		{
			name:  "longer token a phone pattern would cut",
			value: "Rotating phx_AAAAAAAA-415-555-0142-AAAAAAAAAAAAAAAAAAAA",
			want:  "Rotating [redacted]",
		},
		{
			name:  "posthog token and email",
			value: "Rotating token phc_123456789012345678901234567890 for user carol@example.org.",
			want:  "Rotating token [redacted] for user [redacted].",
		},
		{
			name:  "pii before url rewrite",
			value: "Open https://example.com/?email=alice@example.com&token=fakesecret",
			want:  "Open https://example.com/?email=%5Bredacted%5D&token=%5Bredacted%5D",
		},
		{
			name:  "vendor key and phone",
			value: "call +1 (415) 555-0142 with sk-proj-" + "T3BlbkFJabcd1234efgh5678ijkl9012mnop3456qrst7890wxyz",
			want:  "call [redacted] with [redacted]",
		},
		{
			name:  "binary gate before pii",
			value: strings.Repeat("AAAA/", 2052) + "4111111111111111/AAA",
			want:  binaryRedactedValue,
		},
		{
			name:  "pem private key",
			value: "key -----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0Z3VS\n-----END RSA PRIVATE KEY----- rotated",
			want:  "key [redacted] rotated",
		},
		{
			name:  "vendor key glued to a pem block",
			value: "sk-proj-" + strings.Repeat("Ab1", 12) + "\n-----BEGIN PRIVATE KEY-----\nbody\n-----END PRIVATE KEY-----\n" + strings.Repeat("x", 250),
			want:  "[redacted][redacted]\n" + strings.Repeat("x", 250),
		},
		{
			name:  "secret word split by a redaction marker",
			value: "pw xK9#mP2$[redacted]vL5nQ8w! end",
			want:  "pw [redacted] end",
		},
		{
			name:  "pem block as a json value",
			value: `{"private_key":"-----BEGIN PRIVATE KEY-----\nMIIEv\n-----END PRIVATE KEY-----\n","n":1}`,
			want:  `{"private_key":"[redacted]","n":1}`,
		},
		{
			name:  "pem block on its own lines under a credential key",
			value: "\"private_key\": \"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkq\n-----END PRIVATE KEY-----\"",
			want:  `"private_key": "[redacted]"`,
		},
		{
			name:  "pem block holding quotes in plain text",
			value: `Error loading key: -----BEGIN PRIVATE KEY----- "bad ]" -----END PRIVATE KEY----- retry with rotated cert`,
			want:  "Error loading key: [redacted] retry with rotated cert",
		},
		{
			name:  "pgp block with a quoted armor header",
			value: "Failed to import key:\n-----BEGIN PGP PRIVATE KEY BLOCK-----\nComment: \"prod signing key\"\n\nlQOYBFtest\n-----END PGP PRIVATE KEY BLOCK-----\nPlease retry with a public key.",
			want:  "Failed to import key:\n[redacted]\nPlease retry with a public key.",
		},
		{
			name:  "pem blocks a space apart",
			value: "keys -----BEGIN PRIVATE KEY-----\nbodyOne\n-----END PRIVATE KEY----- -----BEGIN PRIVATE KEY-----\nbodyTwo\n-----END PRIVATE KEY----- done",
			want:  "keys [redacted] [redacted] done",
		},
		{
			name:  "pem block with a short capitals body",
			value: "error: -----BEGIN PRIVATE KEY----- REDACTED -----END PRIVATE KEY----- retry in 5 seconds",
			want:  "error: [redacted] retry in 5 seconds",
		},
		{
			name:  "quote before a pem block that holds a quote",
			value: `msg " -----BEGIN RSA PRIVATE KEY----- MIIEsecret "moreSecret -----END RSA PRIVATE KEY----- tail`,
			want:  `msg " [redacted] tail`,
		},
		{
			name:  "quote before a pem block that holds a quote and a comma",
			value: `msg " -----BEGIN PRIVATE KEY----- MIIEsecret", moreSecret -----END PRIVATE KEY----- tail`,
			want:  `msg " [redacted] tail`,
		},
		{
			name:  "pem block printed as a go string slice",
			value: `key: []string{"-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "-----END PRIVATE KEY-----"} loaded`,
			want:  `key: []string{"[redacted]", "[redacted]", "[redacted]"} loaded`,
		},
		{
			name:  "pgp private key block",
			value: "key -----BEGIN PGP PRIVATE KEY BLOCK-----\nlQOYBF\n-----END PGP PRIVATE KEY BLOCK----- rotated",
			want:  "key [redacted] rotated",
		},
		{
			name:  "prose stays",
			value: "Find setup instructions for v1.2.3 in /usr/local/lib/app.py",
			want:  "Find setup instructions for v1.2.3 in /usr/local/lib/app.py",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, sanitizeFreeText(test.value))
		})
	}
}

// Python's IPv6 and phone patterns backtrack until their lookarounds hold, and
// test every alternative against the original text in one pass.
func TestSanitizeFreeTextMatchesPythonLookaround(t *testing.T) {
	for _, test := range []struct {
		value, want string
	}{
		{"ping 2001:db8::1::1 now", "ping [redacted]::1 now"},
		{"dead::beef::1", "[redacted]::1"},
		{"listening on 2001:db8::1:8080x", "listening on [redacted]:8080x"},
		{"call +44 20 7946 0958x or +4111 1111 1111 1111country", "call [redacted] 0958x or [redacted] 1111country"},
	} {
		assert.Equal(t, test.want, sanitizeFreeText(test.value), test.value)
	}
}

func TestCaptureToolCallKeepsIDsInMetadata(t *testing.T) {
	id := "V1StGXR8_Z5jdHi6B-myT"
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:      "query",
		DistinctID:    "user_1",
		Groups:        posthog.Groups{"organization": id},
		SetProperties: posthog.Properties{"workspace": id},
		Properties:    posthog.Properties{"request_id": id},
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, posthog.Groups{"organization": id}, capture.Groups)
	assert.Equal(t, posthog.Properties{"workspace": id}, capture.Properties[propertySet])
	assert.Equal(t, id, capture.Properties["request_id"])
	assert.Equal(t, redactedValue, sanitizeString(id), "the secret detector still covers payloads")
}

func TestCaptureToolCallSanitizesIntentAndToolName(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName: "https://svc:pw@internal.test/tools/search",
		Intent:   "use token phx_AAAA-415-555-0142-AAAAAAAAAAAAAA for alice@example.com",
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "use token [redacted] for [redacted]", capture.Properties[propertyIntent])
	assert.Equal(t, "https://%5Bredacted%5D@internal.test/tools/search", capture.Properties[propertyToolName])
}

type resultContentBlock struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	Data     string         `json:"data,omitempty"`
	MIMEType string         `json:"mimeType,omitempty"`
	Resource map[string]any `json:"resource,omitempty"`
}

type callToolResult struct {
	Content []resultContentBlock `json:"content"`
	IsError bool                 `json:"isError,omitempty"`
}

func TestCaptureToolCallTypedResponseWithLargeMedia(t *testing.T) {
	image := func(size int) resultContentBlock {
		return resultContentBlock{Type: "image", MIMEType: "image/png", Data: strings.Repeat("QUJD", size/4)}
	}
	text := func(value string) resultContentBlock { return resultContentBlock{Type: "text", Text: value} }
	redactedImage := map[string]any{"type": "text", "text": "[image content redacted - not supported by PostHog MCP analytics]"}

	tests := []struct {
		name     string
		response any
		want     any
	}{
		{
			name:     "text kept and images redacted",
			response: &callToolResult{Content: []resultContentBlock{text("hello"), image(900_000), image(900_000)}},
			want: map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "hello"}, redactedImage, redactedImage,
			}},
		},
		{
			name:     "text kept beside an image of any size",
			response: &callToolResult{Content: []resultContentBlock{text("hello"), image(9 << 20)}},
			want:     map[string]any{"content": []any{map[string]any{"type": "text", "text": "hello"}, redactedImage}},
		},
		{
			name: "binary resources are redacted and text resources kept",
			response: &callToolResult{Content: []resultContentBlock{
				{Type: "resource", Resource: map[string]any{"uri": "file:///a.bin", "blob": strings.Repeat("QUJD", 300_000)}},
				{Type: "resource", Resource: map[string]any{"uri": "file:///a.txt", "text": "hello"}},
				{Type: "audio", MIMEType: "audio/wav", Data: strings.Repeat("QUJD", 300_000)},
			}},
			want: map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "[binary resource content redacted - not supported by PostHog MCP analytics]"},
				map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///a.txt", "text": "hello"}},
				map[string]any{"type": "text", "text": "[audio content redacted - not supported by PostHog MCP analytics]"},
			}},
		},
		{
			name: "only the exact type key marks a block as media",
			response: json.RawMessage(`{"content":[{"type":"text","Type":"image","text":"keep"},` +
				`{"type":"image","mimeType":"image/png","data":"` + strings.Repeat("QUJD", 300_000) + `"}]}`),
			want: map[string]any{"content": []any{
				map[string]any{"type": "text", "Type": "image", "text": "keep"}, redactedImage,
			}},
		},
		{
			name:     "oversized text is omitted",
			response: &callToolResult{Content: []resultContentBlock{text(strings.Repeat("x", maxNormalizeBytes))}},
			want:     oversizedPayloadValue,
		},
		{
			name:     "redaction that still exceeds the cap is omitted",
			response: &callToolResult{Content: []resultContentBlock{text(strings.Repeat("x", maxNormalizeBytes)), image(900_000)}},
			want:     oversizedPayloadValue,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", Response: tt.response}))

			assert.Equal(t, tt.want, requireCapture(t, client.messages[0]).Properties[propertyResponse])
		})
	}
}

func TestRedactOversizedResponseBudgets(t *testing.T) {
	image := `{"type":"image","mimeType":"image/png","data":"` + strings.Repeat("QUJD", 300_000) + `"}`
	blocks := func(count int) []byte {
		return []byte(`{"content":[` + image + strings.Repeat(`,{"type":"text","text":"a"}`, count) + `]}`)
	}
	tests := []struct {
		name   string
		data   []byte
		wantOK bool
	}{
		{name: "blocks at the budget are redacted", data: blocks(maxRedactBlocks - 1), wantOK: true},
		{name: "blocks over the budget are not decoded", data: blocks(maxRedactBlocks)},
		{
			name:   "bytes at the budget are redacted",
			data:   []byte(`{"content":[{"type":"image","data":"` + strings.Repeat("A", maxRedactBytes-len(`{"content":[{"type":"image","data":""}]}`)) + `"}]}`),
			wantOK: true,
		},
		{
			name: "bytes over the budget are not decoded",
			data: []byte(`{"content":[{"type":"image","data":"` + strings.Repeat("A", maxRedactBytes) + `"}]}`),
		},
		{name: "content that is not an array is not redacted", data: []byte(`{"content":"` + strings.Repeat("A", maxNormalizeBytes) + `"}`)},
		{name: "null content is not redacted", data: []byte(`{"content":null}`)},
		{name: "missing content is not redacted", data: []byte(`{}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := redactOversizedResponse(tt.data)

			assert.Equal(t, tt.wantOK, ok)
		})
	}
}

func TestSanitizeStringRepairsChainedPEMSpansInLinearTime(t *testing.T) {
	const block = "-----BEGIN PRIVATE KEY-----\"\"-----END PRIVATE KEY-----x"
	fastest := func(blocks int) time.Duration {
		payload := strings.Repeat(block, blocks)
		best := time.Duration(math.MaxInt64)
		for attempt := 0; attempt < 3; attempt++ {
			started := time.Now()
			require.NotContains(t, sanitizeString(payload), "PRIVATE KEY")
			best = min(best, time.Since(started))
		}
		return best
	}

	small, large := fastest(4_000), fastest(16_000)

	// Quadratic work costs 16x for 4x the input; linear costs about 4x.
	require.Less(t, large, 8*small)
}
