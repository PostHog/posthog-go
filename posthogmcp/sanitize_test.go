package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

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

// Both scans of a long intent can end before the `@` that makes a URL's user
// info recognizable, so agreeing on a prefix says nothing about that URL. The
// same holds for a JWT's second `.`, and for a credential's JSON array when both
// cuts land inside one of its later items.
func TestCaptureToolCallNeverKeepsACredentialCutOffByBothScans(t *testing.T) {
	jsonArray := func(first, rest any, n int) string {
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
		{"jwt", strings.Repeat("word ", 310) + "eyJhbGciOiJIUzI1NiJ9.hunter2" + strings.Repeat("A", 1_500) + ".signature1"},
		{"jwt glued to an email", strings.Repeat("word ", 310) + "ada@example.eyJhbGciOiJIUzI1NiJ9.0hunter2" + strings.Repeat("A", 1_500) + ".signature1"},
		{"url glued to an email", "ada@example.https://ada:hunter2" + strings.Repeat("x", 3_100) + "@localhost/"},
		{"json array cut inside true", jsonArray("hunter2", true, 801)},
		{"json array cut inside null", jsonArray("hunter2", nil, 801)},
		{"json array cut after a minus sign", jsonArray("hunter2999", -12, 900)},
		{"json array cut after a long minus sign", jsonArray("hunter2222", -123456, 500)},
		{"json array cut inside false", jsonArray("hunter2999", false, 700)},
		{"encoded url whose authority a slash ends between the cuts", "https://outer.test/?next=https%3A%2F%2Fada%3Ahunter2" + strings.Repeat("x", 2_400) + "%2F" + strings.Repeat("x", 800) + "%40host%2F"},
		{"quoted encoded url cut inside its host", `see "https%3A%2F%2Fada%3Ahunter2%40` + strings.Repeat("h", 2_100) + `%2F" then ` + strings.Repeat("prose ", 300)},
		{"private key block with no footer", pemLine("BEGIN", "") + "\n" + strings.Repeat("hunter2", 1_000)},
		{"url at the start", "https://ada:hunter2" + strings.Repeat("x", 3_080) + "@localhost/"},
		{"url near the limit", strings.Repeat("|", 1_900) + "https://ada:hunter2" + strings.Repeat("x", 1_300) + "@localhost/"},
		{"complete url", "https://ada:hunter2@localhost/" + strings.Repeat("x", 3_080)},
		{"encoded url in a query value", "https://outer.test/?next=https%3A%2F%2Fada%3Ahunter2" + strings.Repeat("x", 3_100) + "%40localhost%2F"},
		{"partly encoded url in a fragment", "https://outer.test/#next=https:%2F%2Fada:hunter2" + strings.Repeat("x", 3_100) + "@localhost/"},
		{"scheme-relative url at the start", "//ada:hunter2" + strings.Repeat("x", 3_080) + "@localhost/"},
		{"scheme-relative url near the limit", strings.Repeat("|", 1_900) + "//ada:hunter2" + strings.Repeat("x", 1_300) + "@localhost/"},
		{"encoded scheme-relative url in a query value", "/outer?next=%2F%2Fada%3Ahunter2" + strings.Repeat("x", 3_100) + "%40localhost%2F"},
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

// Dropping the word that opens an unfinished credential must not keep half of
// an identifier that ends inside that word.
func TestCaptureToolCallNeverKeepsPartOfAnIdentifierBeforeAnUnfinishedCredential(t *testing.T) {
	for _, test := range []struct {
		name, intent string
	}{
		{"card glued to a url", "4111 1111 1111 1111.https://u:" + strings.Repeat("x", 3_100) + "@h/"},
		{"card glued to a jwt", "4111 1111 1111 1111.eyJhbGciOiJIUzI1NiJ9.0" + strings.Repeat("A", 3_100) + ".signature1"},
		{"card ending at the limit, glued to a jwt", strings.Repeat("word ", 405) + "see 4111 1111 1111 1111eyJhbGciOiJIUzI1NiJ9.hunter2" + strings.Repeat("A", 1_500) + ".signature1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", DistinctID: "user_1", Intent: test.intent}))
			got := requireCapture(t, client.messages[0]).Properties[propertyIntent].(string)
			assert.NotContains(t, got, "4111 1111 1111")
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
		{"bare word that starts with a digit", `{"api_key":` + digitLedKey + `}`, `{"api_key":"[redacted]"}`},
		{"boolean", `{"access-token":true}`, `{"access-token":"[redacted]"}`},
		{"cut off at the end of the text", `{"refresh_token":"abcdefgh`, `{"refresh_token":"[redacted]"`},
		{"cut off after an escape", `{"private_key":"abc\`, `{"private_key":"[redacted]"`},
		{"array", `{"Authorization":["Bearer x"]}`, `{"Authorization":"[redacted]"}`},
		{"indented array", "{\"cookie\": [\n  \"a=1\",\n  \"b=2\"\n]}", `{"cookie": "[redacted]"}`},
		{"array cut off", `{"set-cookie":["a=1","b=2`, `{"set-cookie":"[redacted]"`},
		{"array cut inside a literal", `{"token": ["hunter2", tru`, `{"token": "[redacted]"`},
		{"array cut inside a literal before a newline", "{\"token\": [\"hunter2\", tru\n", `{"token": "[redacted]"`},
		{"inside prose", `retry failed: "token": "abc"`, `retry failed: "token": "[redacted]"`},
		{"unclosed in prose stops at the line", "\"token\": \"abc\nnext \"line\"", "\"token\": \"[redacted]\"\nnext \"line\""},
		{"escaped key", `{"pass\u0077ord":"hunter2"}`, `{"pass\u0077ord":"[redacted]"}`},
		{"key only contains a sensitive word", `{"password_hint":"pet"}`, `{"password_hint":"pet"}`},
		{"null", `{"token":null}`, `{"token":null}`},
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

func TestCaptureToolCallKeepsLowercaseIdentifiersWithNumbers(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		DistinctID: "user_1",
		Intent:     "compare orders_shipped_within_30_days with checkout_latency_seconds_p95 and k3x9_q7m2_z8w4_p1v6_r5t0",
		Parameters: map[string]any{
			"metric": "http.server.duration_p99",
			"model":  "claude-sonnet-4-20250514",
			"secret": "vortex17-jigsaw4-quartz8-nymph29",
		},
		Response: map[string]any{
			"content": []any{
				map[string]any{
					"type": "text",
					"text": "orders_shipped_within_30_days 42 checkout_latency_seconds_p95 k3x9_q7m2_z8w4_p1v6_r5t0",
				},
			},
		},
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(
		t,
		"compare orders_shipped_within_30_days with checkout_latency_seconds_p95 and [redacted]",
		capture.Properties[propertyIntent],
	)
	assert.Equal(t, map[string]any{
		"metric": "http.server.duration_p99",
		"model":  "claude-sonnet-4-20250514",
		"secret": redactedValue,
	}, capture.Properties[propertyParameters])
	content := capture.Properties[propertyResponse].(map[string]any)["content"].([]any)
	assert.Equal(
		t,
		"orders_shipped_within_30_days 42 checkout_latency_seconds_p95 [redacted]",
		content[0].(map[string]any)["text"],
	)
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

func TestCaptureToolCallRedactsCredentialsInRelativeURLs(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName: "login",
		Response: map[string]any{"content": []any{map[string]any{
			"type": "text", "text": "Redirect to /callback?code=fakesecret&state=xyz",
		}}},
		IsError: true,
		Error:   errors.New("GET //svc:fakepass@internal.test/doc failed"),
	}))

	capture := requireCapture(t, client.messages[0])
	content := capture.Properties[propertyResponse].(map[string]any)["content"].([]any)
	assert.Equal(t, "Redirect to /callback?code=%5Bredacted%5D&state=xyz", content[0].(map[string]any)["text"])
	assert.Equal(t, "GET //%5Bredacted%5D@internal.test/doc failed", capture.Properties[propertyErrorMessage])
}

// The word-level detectors split on spaces, and a key block's markers hold
// spaces, so they never saw a block whole and kept its body.
func TestCaptureToolCallRedactsPrivateKeyBlocks(t *testing.T) {
	serviceAccount, err := json.Marshal(map[string]any{"private_key": fakePrivateKey(""), "project_id": "demo"})
	require.NoError(t, err)
	note, err := json.Marshal(map[string]any{"a": 1, "note": "loaded " + fakePrivateKey("EC ")})
	require.NoError(t, err)
	pgpBlock := "-----BEGIN PGP PRIVATE " + "KEY BLOCK-----\nComment: \"prod signing key\"\n\nnot-a-key\n-----END PGP PRIVATE " + "KEY BLOCK-----"

	for _, test := range []struct {
		name, value, want string
	}{
		{"a block in prose", "key " + fakePrivateKey("RSA ") + " rotated", "key [redacted] rotated"},
		{"a block with no footer", "key " + pemLine("BEGIN", "") + "\nnot-a-key\nnot-a-key-either", "key [redacted]"},
		{"a block that holds quotes", "load: " + pemLine("BEGIN", "") + ` "abc" ` + pemLine("END", "") + " retry", "load: [redacted] retry"},
		{"a PGP block with a quoted header", "import:\n" + pgpBlock + "\nretry with a public key", "import:\n[redacted]\nretry with a public key"},
		{"a service account", string(serviceAccount), `{"private_key":"[redacted]","project_id":"demo"}`},
		{"a block in a JSON string", string(note), `{"a":1,"note":"loaded [redacted]"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "load_key",
				DistinctID: "user_1",
				Intent:     test.value,
				Parameters: map[string]any{"body": test.value},
			}))
			props := requireCapture(t, client.messages[0]).Properties
			assert.Equal(t, test.want, props[propertyIntent])
			assert.Equal(t, test.want, props[propertyParameters].(map[string]any)["body"])
		})
	}
}

// Replacing a key block removes the spaces in its markers. The words on either
// side of it must still be judged apart, as they were while the markers split
// them.
func TestCaptureToolCallRedactsAVendorKeyBesideAPrivateKeyBlock(t *testing.T) {
	apiKey := "sk-" + "proj-" + strings.Repeat("Ab1", 12)
	rawBlock := pemLine("BEGIN", "") + "\nbody\n" + pemLine("END", "")
	for _, test := range []struct {
		name, value string
	}{
		{"a raw block under a credential key", apiKey + "\n\"private_key\":\"" + rawBlock + "\"\n" + strings.Repeat("x", 250)},
		{"a compact object", `{"k":"` + apiKey + `","private_key":"` + rawBlock + `","pad":"` + strings.Repeat("x", 200) + `"}`},
		{"a marshaled object", string(marshaled(t, map[string]any{"k": apiKey, "private_key": rawBlock, "z_pad": strings.Repeat("x", 200)}))},
		{"a colon-prefixed key", "api:" + apiKey + "\n" + rawBlock + "\n" + strings.Repeat("x", 250)},
		{"a url with a plain query value", "https://example.test/?q=" + apiKey + "\n" + rawBlock + "\n" + strings.Repeat("x", 250)},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "debug",
				DistinctID: "user_1",
				Intent:     test.value,
				Parameters: map[string]any{"body": test.value},
			}))
			props := requireCapture(t, client.messages[0]).Properties
			assert.NotContains(t, props[propertyIntent], apiKey)
			assert.NotContains(t, props[propertyParameters].(map[string]any)["body"], apiKey)
		})
	}
}

// A key block's body is redacted with it, whatever quotes sit around its
// markers.
func TestCaptureToolCallRedactsTheBodyOfAQuotedPrivateKeyBlock(t *testing.T) {
	bodyLine := "MIIEvQIBADAN" + "BgkqhkiG9w0BAQEFAASC"
	for _, test := range []struct {
		name, value string
	}{
		{"quoted markers around an unquoted body", `failed to load "` + pemLine("BEGIN", "") + "\":\n" + bodyLine + "\n\"" + pemLine("END", "") + `"`},
		{"an unclosed quote before the footer", `msg " ` + pemLine("BEGIN", "") + "\",\n" + bodyLine + "\nnote: \"unclosed\n" + pemLine("END", "")},
		{"a raw block under a credential key", `{"private_key":"` + pemLine("BEGIN", "") + "\n" + bodyLine + "\n" + pemLine("END", "") + `","user":"alice"}`},
		{"a raw block under a credential key, with END text on its header line", `{"private_key":"` + pemLine("BEGIN", "") + " -----END x\n" + bodyLine + "\n" + pemLine("END", "") + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "load_key",
				DistinctID: "user_1",
				Intent:     test.value,
				Parameters: map[string]any{"body": test.value},
			}))
			props := requireCapture(t, client.messages[0]).Properties
			assert.NotContains(t, props[propertyIntent], bodyLine)
			assert.NotContains(t, props[propertyParameters].(map[string]any)["body"], bodyLine)
		})
	}
}

// A credential member that holds a whole block is redacted whole, even when an
// earlier string opens a block that never closes.
func TestCaptureToolCallRedactsTextAfterABlockInACredentialMember(t *testing.T) {
	block := pemLine("BEGIN", "") + `\nbody\n` + pemLine("END", "")
	for _, test := range []struct {
		name, value string
	}{
		{"a footerless block before it", `{"note":"` + pemLine("BEGIN", "") + `","private_key":"` + block + `\npassphrase hunter2"}`},
		{"a footerless block under a neutral key", `{"hint":"` + pemLine("BEGIN", "") + `","secret":"` + block + `\npassphrase hunter2","user":"alice"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "load_key",
				DistinctID: "user_1",
				Intent:     test.value,
				Parameters: map[string]any{"body": test.value},
			}))
			props := requireCapture(t, client.messages[0]).Properties
			assert.NotContains(t, props[propertyIntent], "hunter2")
			assert.NotContains(t, props[propertyParameters].(map[string]any)["body"], "hunter2")
		})
	}
}

// A key block whose header and footer sit in different JSON strings takes the
// brackets between them, so the JSON pass reads members before blocks go. The
// array's redaction keeps the header, so the block pass still takes the key
// material that follows, whichever member it sits in.
func TestCaptureToolCallRedactsACredentialArrayBeforeAKeyBlock(t *testing.T) {
	body := "MHcCAQEEIFakeBodyFakeBodyFakeBodyFakeBody1234=="
	for _, test := range []struct {
		name, value, want string
	}{
		{"a footer in the next member", `{"token":["hunter2","` + pemLine("BEGIN", "") + `"],"note":"` + pemLine("END", "") + `"}`, `{"token":"[redacted]"}`},
		{"a body and footer in the next member", `{"token":["` + pemLine("BEGIN", "EC ") + `"],"note":"` + body + `\n` + pemLine("END", "EC ") + `"}`, `{"token":"[redacted]"}`},
		{"a body and footer in a later member", `{"token":["` + pemLine("BEGIN", "EC ") + `"],"note":"` + body + `","z":"` + pemLine("END", "EC ") + `"}`, `{"token":"[redacted]"}`},
		{"a sensitive member that ends in an unclosed block", `{"note":"` + pemLine("BEGIN", "") + `","private_key":"` + pemLine("BEGIN", "") + `\n` + body + `\n` + pemLine("END", "") + ` hunter2 ` + pemLine("BEGIN", "") + `"}`, `{"note":"[redacted]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "load_key",
				DistinctID: "user_1",
				Intent:     test.value,
				Parameters: map[string]any{"body": test.value},
			}))
			props := requireCapture(t, client.messages[0]).Properties
			assert.Equal(t, test.want, props[propertyIntent])
			assert.Equal(t, test.want, props[propertyParameters].(map[string]any)["body"])
		})
	}
}

func marshaled(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}

// The placeholder a key block leaves for the word-level detectors is U+E000
// followed by U+E001, and the text's own U+E000 is escaped, so a character the
// text holds is never read as one.
func TestSanitizeStringKeepsAStrayPrivateUseCharacterInItsWord(t *testing.T) {
	word := "Ab1Cd2Ef3G" + stray + "h4Ij5Kl6Mn"
	block := pemLine("BEGIN", "") + "\nbody\n" + pemLine("END", "")
	for _, test := range []struct {
		name, value, want string
	}{
		{"alone", "password is " + word, "password is " + redactedValue},
		{"beside a key block", word + " " + block, redactedValue + " " + redactedValue},
		{"in a sensitive member beside a key block", `{"password":"a` + stray + `b","k":"` + block + `"}`, `{"password":"[redacted]","k":"[redacted]"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, sanitizeString(test.value))
		})
	}
}

const stray = "\uE000"

func TestSanitizeStringReturnsOnTextHoldingEveryCharacter(t *testing.T) {
	var everyCharacter strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if utf8.ValidRune(r) {
			everyCharacter.WriteRune(r)
		}
	}
	done := make(chan string, 1)
	go func() { done <- sanitizeString(pemKeyHint + " " + everyCharacter.String()) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("sanitizeString did not return")
	}
}

func TestSanitizeNameRedactsAKeyBlockUnderACredentialKey(t *testing.T) {
	for _, test := range []struct {
		name, value, want string
	}{
		{"a stray private-use character", `{"password":"a` + stray + `b"}`, `{"password":"[redacted]"}`},
		{"a raw-newline pem block", `{"private_key":"` + pemLine("BEGIN", "") + "\nbody\n" + pemLine("END", "") + `"}`, `{"private_key":"[redacted]"}`},
		{"a raw-newline pgp block", `{"private_key":"` + pgpLine("BEGIN") + "\nbody\n" + pgpLine("END") + `"}`, `{"private_key":"[redacted]"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, sanitizeName(test.value))
		})
	}
}
