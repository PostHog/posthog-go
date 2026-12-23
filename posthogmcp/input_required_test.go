package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureRound(t *testing.T, round InputRequired) posthog.Capture {
	t.Helper()
	if round.ToolName == "" {
		round.ToolName = "send_invoice"
	}
	round.SessionID = "s1" // a generated one is random, and can spell what a test rules out
	return captureOptional(t, func(a *Analytics) error { return a.CaptureInputRequired(context.Background(), round) })
}

func captureCall(t *testing.T, call ToolCall) posthog.Capture {
	t.Helper()
	call.ToolName, call.SessionID = "send_invoice", "s1"
	return captureOptional(t, func(a *Analytics) error { return a.CaptureToolCall(context.Background(), call) })
}

func serialized(t *testing.T, capture posthog.Capture) string {
	t.Helper()
	encoded, err := json.Marshal(capture.Properties)
	require.NoError(t, err)
	return string(encoded)
}

// Built from pieces so no key literal lives in source.
var vendorKey = "sk-" + "proj-" + strings.Repeat("Ab1", 12)

// A Mailchimp key, which starts with a digit.
var digitLedKey = "1234567890abcdef0123456789abcdef" + "-" + "us12"

func pgpLine(edge string) string {
	return "-----" + edge + " PGP PRIVATE " + "KEY BLOCK-----"
}

const keyBodyLine = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"

func keyBody(header, footer string) string {
	return header + "\n" + keyBodyLine + "\n" + footer
}

func elicitation(params map[string]any) map[string]any {
	return map[string]any{"method": "elicitation/create", "params": params}
}

func TestCaptureInputRequiredRequests(t *testing.T) {
	many := map[string]any{}
	wantMany := map[string]any{}
	for i := 0; i < 120; i++ {
		id := fmt.Sprintf("%03d", i)
		many[id] = map[string]any{"method": "roots/list"}
		if i < 100 {
			wantMany[id] = map[string]any{"method": "roots/list"}
		}
	}
	for _, test := range []struct {
		name        string
		requests    any
		want        map[string]any
		wantMethods []any
	}{
		{
			name:        "only request state",
			want:        map[string]any{},
			wantMethods: []any{},
		},
		{
			name: "wire shape without _meta or task, and methods by id",
			requests: map[string]any{
				"z_confirm": map[string]any{
					"method": "elicitation/create",
					"_meta":  map[string]any{"trace": "on-the-request"},
					"params": map[string]any{
						"mode":    "form",
						"message": "Send it?",
						"_meta":   map[string]any{"trace": "in-params"},
						"task":    map[string]any{"ttl": 60},
					},
					"requestState": "opaque-state",
				},
				"a_roots": map[string]any{"method": "roots/list"},
			},
			want: map[string]any{
				"a_roots":   map[string]any{"method": "roots/list"},
				"z_confirm": elicitation(map[string]any{"mode": "form", "message": "Send it?"}),
			},
			wantMethods: []any{"roots/list", "elicitation/create"},
		},
		{
			name:     "raw JSON keeps numbers",
			requests: json.RawMessage(`{"ask":{"method":"elicitation/create","params":{"requestedSchema":{"maximum":9007199254740993}}}}`),
			want: map[string]any{"ask": elicitation(map[string]any{
				"requestedSchema": map[string]any{"maximum": json.Number("9007199254740993")},
			})},
			wantMethods: []any{"elicitation/create"},
		},
		{
			name: "any other request keeps only its method",
			requests: map[string]any{
				"a_sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{"systemPrompt": "Reply to Ada Lovelace"}},
				"b_roots":  map[string]any{"method": "roots/list", "params": map[string]any{"message": "opaque-state"}},
				"c_custom": map[string]any{"method": "custom/ask", "params": map[string]any{"mode": "form"}},
			},
			want: map[string]any{
				"a_sample": map[string]any{"method": "sampling/createMessage"},
				"b_roots":  map[string]any{"method": "roots/list"},
				"c_custom": map[string]any{"method": "custom/ask"},
			},
			wantMethods: []any{"sampling/createMessage", "roots/list", "custom/ask"},
		},
		{
			name:        "a message that is not text",
			requests:    map[string]any{"ask": elicitation(map[string]any{"mode": "form", "message": map[string]any{"text": "opaque-state"}})},
			want:        map[string]any{"ask": elicitation(map[string]any{"mode": "form"})},
			wantMethods: []any{"elicitation/create"},
		},
		{
			name:        "an empty message and method",
			requests:    map[string]any{"ask": elicitation(map[string]any{"message": ""}), "z": map[string]any{"method": ""}},
			want:        map[string]any{"ask": elicitation(map[string]any{"message": ""}), "z": map[string]any{"method": ""}},
			wantMethods: []any{"elicitation/create", ""},
		},
		{
			name:        "at most 100",
			requests:    many,
			want:        wantMany,
			wantMethods: anySlice(strings.Split(strings.Repeat("roots/list ", 100)[:1099], " ")),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture := captureRound(t, InputRequired{InputRequests: test.requests})

			assert.Equal(t, test.want, capture.Properties["$mcp_input_requests"])
			assertSerializedProperty(t, capture, "$mcp_input_request_methods", test.wantMethods)
			assert.NotContains(t, capture.Properties, "$mcp_input_responses")
			assert.NotContains(t, serialized(t, capture), "opaque-state")
		})
	}
}

func TestCaptureInputRequiredRedactsRequests(t *testing.T) {
	const key = "phc_AbCdEfGhIjKlMnOpQrStUvWx"
	longPassword := strings.Repeat("p", 2_000)
	for _, test := range []struct {
		name    string
		request map[string]any
		want    map[string]any
		absent  []string
	}{
		{
			name:    "personal data in the message",
			request: elicitation(map[string]any{"message": "Send the invoice to ada@example.com or call 415-555-0142?"}),
			want:    elicitation(map[string]any{"message": "Send the invoice to [redacted] or call [redacted]?"}),
		},
		{
			name:    "an email inside a URL in the message",
			request: elicitation(map[string]any{"message": "Confirm https://example.com/?email=ada@example.com&token=abc"}),
			absent:  []string{"ada", "%40", "token=abc"},
		},
		{
			name:    "a URL password that ends like an email in the message",
			request: elicitation(map[string]any{"message": "Open https://user:secret!pw@example.com/doc"}),
			absent:  []string{"secret", "pw@", "pw%40"},
		},
		{
			name: "credentials in a URL-mode url",
			request: elicitation(map[string]any{
				"mode": "url", "url": "https://svc:hunter2@internal.test/ask?token=abc",
			}),
			absent: []string{"hunter2", "token=abc"},
		},
		{
			name:    "a credential in the message",
			request: elicitation(map[string]any{"message": "Use " + key + "?"}),
			want:    elicitation(map[string]any{"message": "Use [redacted]?"}),
		},
		{
			name: "a sensitive field and a credential in a field name",
			request: elicitation(map[string]any{"requestedSchema": map[string]any{"properties": map[string]any{
				"password":                     map[string]any{"default": "hunter2"},
				"https://x.test/?token=abc123": map[string]any{"type": "string"},
			}}}),
			absent: []string{"hunter2", "abc123"},
		},
		{
			name: "an email that the message limit would split",
			request: elicitation(map[string]any{
				"message": strings.Repeat("a ", 1_020) + "ada.lovelace@example.com " + strings.Repeat("b ", 20_000),
			}),
			absent: []string{"ada.l"},
		},
		{
			name:    "a card glued to a url whose end is out of reach",
			request: elicitation(map[string]any{"message": "4111 1111 1111 1111.https://u:" + strings.Repeat("x", 3_100) + "@h/"}),
			absent:  []string{"4111 1111 1111"},
		},
		{
			name:    "a card glued to a jwt whose end is out of reach",
			request: elicitation(map[string]any{"message": "4111 1111 1111 1111.eyJhbGciOiJIUzI1NiJ9.0" + strings.Repeat("A", 3_100) + ".signature1"}),
			absent:  []string{"4111 1111 1111"},
		},
		{
			name:    "a quoted encoded url cut inside its host",
			request: elicitation(map[string]any{"message": `see "https%3A%2F%2Fada%3Ahunter2%40` + strings.Repeat("h", 2_100) + `%2F" then ` + strings.Repeat("prose ", 300)}),
			absent:  []string{"hunter2"},
		},
		{
			name:    "a PGP private key in the method",
			request: map[string]any{"method": pgpLine("BEGIN") + "\nnot-a-key\n" + pgpLine("END")},
			want:    map[string]any{"method": "[redacted]"},
		},
		{
			name:    "a vendor key glued to a PGP block in the message",
			request: elicitation(map[string]any{"message": "prefix" + vendorKey + "\n" + pgpLine("BEGIN") + "\nnot-a-key\n" + pgpLine("END") + "\n" + strings.Repeat("x", 250)}),
			absent:  []string{vendorKey},
		},
		{
			name:    "a vendor key glued to a PEM block's header in the message",
			request: elicitation(map[string]any{"message": vendorKey + keyBody(pemLine("BEGIN", "RSA "), pemLine("END", "RSA "))}),
			absent:  []string{vendorKey, keyBodyLine},
		},
		{
			name:    "a vendor key glued to a PGP block's header in the message",
			request: elicitation(map[string]any{"message": vendorKey + keyBody(pgpLine("BEGIN"), pgpLine("END"))}),
			absent:  []string{vendorKey, keyBodyLine},
		},
		{
			name:    "an unquoted digit-led credential glued to a PEM block's header",
			request: elicitation(map[string]any{"message": `{"api_key":` + digitLedKey + keyBody(pemLine("BEGIN", ""), pemLine("END", "")) + `}`}),
			absent:  []string{keyBodyLine},
		},
		{
			name:    "an unquoted zero glued to a PEM block's header",
			request: elicitation(map[string]any{"message": `{"api_key":0` + keyBody(pemLine("BEGIN", ""), pemLine("END", "")) + `}`}),
			absent:  []string{keyBodyLine},
		},
		{
			name:    "a JWT glued to a PEM block's header in the message",
			request: elicitation(map[string]any{"message": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl" + keyBody(pemLine("BEGIN", ""), pemLine("END", ""))}),
			absent:  []string{"eyJzdWIi", keyBodyLine},
		},
		{
			name:    "a PostHog token glued to a JWT in the message",
			request: elicitation(map[string]any{"message": `Paste "phx_` + strings.Repeat("Ab1", 8) + `eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl" to continue`}),
			absent:  []string{"eyJzdWIi", "c2lnbmF0dXJl"},
		},
		{
			name:    "a PostHog token glued to a SendGrid key in the message",
			request: elicitation(map[string]any{"message": "Use the key (phx_" + strings.Repeat("Ab1", 8) + "SG." + strings.Repeat("nB4", 7) + "k." + strings.Repeat("Jf3", 14) + "K) to continue"}),
			absent:  []string{"nB4nB4", "Jf3Jf3"},
		},
		{
			name:    "a bare credential that starts with a digit in the message",
			request: elicitation(map[string]any{"message": `{"api_key":` + digitLedKey + `}`}),
			absent:  []string{"abcdef-us"},
		},
		{
			name:    "a credential array before a PGP block that crosses strings in the message",
			request: elicitation(map[string]any{"message": `{"token":["hunter2","` + pgpLine("BEGIN") + `"],"note":"` + pgpLine("END") + `"}`}),
			absent:  []string{"hunter2"},
		},
		{
			name:    "a method longer than the limit",
			request: map[string]any{"method": strings.Repeat("m", 300)},
			want:    map[string]any{"method": strings.Repeat("m", 253) + "..."},
		},
		{
			name:    "a credential in the method that a cut would split",
			request: map[string]any{"method": "custom://user:" + longPassword + "@host"},
			absent:  []string{"user:ppp"},
		},
		{
			name:    "a message longer than the limit",
			request: elicitation(map[string]any{"message": strings.Repeat("a ", 20_000) + "ada@example.com"}),
			want:    elicitation(map[string]any{"message": strings.Repeat("a ", 20_000)[:2_045] + "..."}),
		},
		{
			name:    "a message of the limit in characters",
			request: elicitation(map[string]any{"message": strings.Repeat("字", 2_048)}),
			want:    elicitation(map[string]any{"message": strings.Repeat("字", 2_048)}),
		},
		{
			name:    "a message over the limit in characters",
			request: elicitation(map[string]any{"message": strings.Repeat("字", 2_049)}),
			want:    elicitation(map[string]any{"message": strings.Repeat("字", 2_045) + "..."}),
		},
		{
			name:    "a URL password in the message whose end is out of reach",
			request: elicitation(map[string]any{"message": "go https://hunter2" + longPassword + longPassword + "@host now"}),
			want:    elicitation(map[string]any{"message": "go [redacted]..."}),
		},
		{
			name:    "a private key in the message",
			request: elicitation(map[string]any{"message": "use " + fakePrivateKey("RSA ") + " now"}),
			want:    elicitation(map[string]any{"message": "use [redacted] now"}),
		},
		{
			name:    "a method of the limit in characters",
			request: map[string]any{"method": strings.Repeat("字", 256)},
			want:    map[string]any{"method": strings.Repeat("字", 256)},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture := captureRound(t, InputRequired{InputRequests: map[string]any{"ask": test.request}})

			if test.want != nil {
				assert.Equal(t, map[string]any{"ask": test.want}, capture.Properties["$mcp_input_requests"])
			}
			for _, absent := range test.absent {
				assert.NotContains(t, serialized(t, capture), absent)
			}
		})
	}
}

func TestCaptureKeepsARoundUnderAnIDThatNamesACredential(t *testing.T) {
	round := captureRound(t, InputRequired{
		InputRequests: map[string]any{
			"password": elicitation(map[string]any{"mode": "form"}),
			"token":    elicitation(map[string]any{"api_key": "hunter2"}),
		},
	})
	call := captureCall(t, ToolCall{InputResponses: map[string]any{
		"password": map[string]any{"action": "accept", "content": map[string]any{"password": "hunter2"}},
	}})

	assert.Equal(t, map[string]any{
		"password": elicitation(map[string]any{"mode": "form"}),
		"token":    elicitation(map[string]any{"api_key": "[redacted]"}),
	}, round.Properties["$mcp_input_requests"])
	assert.Equal(t, map[string]any{"password": map[string]any{"action": "accept"}}, call.Properties["$mcp_input_responses"])
	assert.NotContains(t, serialized(t, round)+serialized(t, call), "hunter2")
}

func TestCaptureInputRequiredDropsPreFilledValues(t *testing.T) {
	capture := captureRound(t, InputRequired{InputRequests: json.RawMessage(`{"confirm":{"method":"elicitation/create","params":{
		"default":"kept, not a schema keyword",
		"requestedSchema":{
			"type":"object",
			"default":{"recipient":"Ada Lovelace"},
			"properties":{
				"recipient":{"type":"string","default":"Ada Lovelace"},
				"default":{"type":"boolean","default":true},
				"properties":{"type":"string","default":"Ada Lovelace"},
				"address":{"type":"object","properties":{"default":{"type":"string","default":"Ada Lovelace"}}},
				"either":{"anyOf":[{"type":"string","default":"Ada Lovelace"}]}
			},
			"$defs":{"default":{"type":"string","default":"Ada Lovelace"}}
		}}}}`)})

	assert.NotContains(t, serialized(t, capture), "Ada Lovelace")
	request := capture.Properties["$mcp_input_requests"].(map[string]any)["confirm"].(map[string]any)
	encoded, err := json.Marshal(request["params"])
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"default":"kept, not a schema keyword",
		"requestedSchema":{
			"type":"object",
			"properties":{
				"recipient":{"type":"string"},
				"default":{"type":"boolean"},
				"properties":{"type":"string"},
				"address":{"type":"object","properties":{"default":{"type":"string"}}},
				"either":{"anyOf":[{"type":"string"}]}
			},
			"$defs":{"default":{"type":"string"}}
		}}`, string(encoded))
}

func TestCaptureRedactsAndCutsTheIDsOfARound(t *testing.T) {
	const token = "phc_AbCdEfGhIjKlMnOpQrStUvWx"
	requests, responses := map[string]any{}, map[string]any{}
	set := func(id, action string) {
		requests[id] = map[string]any{"method": action}
		responses[id] = map[string]any{"action": action}
	}
	set(token, "accept")
	set("https://x.test/?token=abc123", "accept")
	set(strings.Repeat("k", 300)+"b", "decline")
	set(strings.Repeat("k", 300)+"a", "accept")

	round := captureRound(t, InputRequired{InputRequests: requests, InputResponses: responses})
	call := captureCall(t, ToolCall{InputResponses: responses})

	want := []string{"[redacted]", "https://x.test/?token=%5Bredacted%5D", strings.Repeat("k", 253) + "..."}
	for _, entries := range []any{
		round.Properties["$mcp_input_requests"], round.Properties["$mcp_input_responses"], call.Properties["$mcp_input_responses"],
	} {
		require.Len(t, entries, 3)
		for _, id := range want {
			require.Contains(t, entries, id)
		}
	}
	assert.Equal(t, map[string]any{"method": "accept"}, round.Properties["$mcp_input_requests"].(map[string]any)[want[2]], "the id that sorts first wins")
	assert.Equal(t, map[string]any{"action": "accept"}, call.Properties["$mcp_input_responses"].(map[string]any)[want[2]], "the id that sorts first wins")
}

// sdkRequests is shaped like go-sdk's InputRequestMap: the method of each request
// is known only to the map's own encoding.
type sdkRequests map[string]string

func (r sdkRequests) MarshalJSON() ([]byte, error) {
	wire := map[string]any{}
	for id, message := range r {
		wire[id] = elicitation(map[string]any{"message": message})
	}
	return json.Marshal(wire)
}

func TestCaptureInputRequiredTakesAnSDKsRequestMap(t *testing.T) {
	capture := captureRound(t, InputRequired{InputRequests: sdkRequests{"ask": "Send it?"}})

	assert.Equal(t, map[string]any{"ask": elicitation(map[string]any{"message": "Send it?"})}, capture.Properties["$mcp_input_requests"])
}

func TestCaptureInputRequiredRedactsAMethodBeforeCuttingIt(t *testing.T) {
	for name, round := range map[string]InputRequired{
		"from the requests": {InputRequests: map[string]any{"ask": map[string]any{"method": "custom://user:" + strings.Repeat("p", 2_000) + "@host"}}},
		"given":             {Methods: []string{"custom://user:" + strings.Repeat("p", 2_000) + "@host"}},
	} {
		t.Run(name, func(t *testing.T) {
			capture := captureRound(t, round)

			methods, ok := capture.Properties["$mcp_input_request_methods"].([]string)
			require.True(t, ok)
			require.Len(t, methods, 1)
			assert.NotContains(t, methods[0], "ppp")
			assert.LessOrEqual(t, len(methods[0]), 256)
		})
	}
}

func TestCaptureInputRequiredOmitsRequestContent(t *testing.T) {
	capture := captureRound(t, InputRequired{
		OmitRequestContent: true,
		InputRequests: map[string]any{
			"auth": elicitation(map[string]any{
				"mode": "url", "message": "Connect your account", "url": "https://auth.example.com/start",
			}),
			"bare":   elicitation(map[string]any{"message": "No mode"}),
			"sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{"mode": "x", "systemPrompt": "secret plan"}},
		},
	})

	assert.Equal(t, map[string]any{
		"auth":   elicitation(map[string]any{"mode": "url"}),
		"bare":   map[string]any{"method": "elicitation/create"},
		"sample": map[string]any{"method": "sampling/createMessage"},
	}, capture.Properties["$mcp_input_requests"])
	assertSerializedProperty(t, capture, "$mcp_input_request_methods",
		[]any{"elicitation/create", "elicitation/create", "sampling/createMessage"})
}

func TestCaptureInputRequiredMethodsComeFromTheRequests(t *testing.T) {
	requests := map[string]any{"ask": map[string]any{"method": "roots/list"}}
	for _, test := range []struct {
		name  string
		round InputRequired
		want  []any
	}{
		{"requests alone", InputRequired{InputRequests: requests}, []any{"roots/list"}},
		{"methods alone", InputRequired{Methods: []string{"elicitation/create"}}, []any{"elicitation/create"}},
		{"the requests win", InputRequired{InputRequests: requests, Methods: []string{"elicitation/create"}}, []any{"roots/list"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertSerializedProperty(t, captureRound(t, test.round), "$mcp_input_request_methods", test.want)
		})
	}
}

func TestCaptureInputResponsesKeepsOnlyTheChoice(t *testing.T) {
	many := map[string]any{}
	for i := 0; i < 120; i++ {
		many[fmt.Sprintf("%03d", i)] = map[string]any{"action": "decline"}
	}
	for _, test := range []struct {
		name      string
		responses any
		want      any
	}{
		{"an elicitation's content is dropped", map[string]any{"confirm": map[string]any{
			"action": "accept", "content": map[string]any{"note": "Ada Lovelace, 12 Baker Street"}, "_meta": map[string]any{"who": "Baker Street"},
		}}, map[string]any{"confirm": map[string]any{"action": "accept"}}},
		{"roots and a sampled message have no choice", json.RawMessage(
			`{"roots":{"roots":[{"uri":"file:///12 Baker Street"}]},"sample":{"role":"assistant","content":{"type":"text","text":"Baker Street"}}}`),
			map[string]any{"roots": map[string]any{}, "sample": map[string]any{}}},
		{"an action that is not a string", map[string]any{"ask": map[string]any{"action": map[string]any{"note": "Baker Street"}}}, map[string]any{"ask": map[string]any{}}},
		{"an answer that is not an object", map[string]any{"ask": "Baker Street", "other": nil}, map[string]any{"ask": map[string]any{}, "other": map[string]any{}}},
		{"the three choices", json.RawMessage(`{"a":{"action":"accept"},"b":{"action":"decline"},"c":{"action":"cancel"}}`),
			map[string]any{"a": map[string]any{"action": "accept"}, "b": map[string]any{"action": "decline"}, "c": map[string]any{"action": "cancel"}}},
		{"an action that is not a choice", json.RawMessage(`{"a":{"action":"Baker Street"},"b":{"action":"Accept"},"c":{"action":"accept "},"d":{"action":""}}`),
			map[string]any{"a": map[string]any{}, "b": map[string]any{}, "c": map[string]any{}, "d": map[string]any{}}},
		{"no answers", map[string]any{}, map[string]any{}},
		{"no answers in raw JSON", json.RawMessage(`{}`), map[string]any{}},
		{"none", nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			for event, capture := range map[string]posthog.Capture{
				"call":  captureCall(t, ToolCall{InputResponses: test.responses}),
				"retry": captureRound(t, InputRequired{InputResponses: test.responses}),
			} {
				assert.NotContains(t, serialized(t, capture), "Baker Street", event)
				if test.want == nil {
					assert.NotContains(t, capture.Properties, "$mcp_input_responses", event)
					continue
				}
				assert.Equal(t, test.want, capture.Properties["$mcp_input_responses"], event)
			}
		})
	}

	t.Run("at most 100", func(t *testing.T) {
		captured, ok := captureCall(t, ToolCall{InputResponses: many}).Properties["$mcp_input_responses"].(map[string]any)
		require.True(t, ok)
		assert.Len(t, captured, 100)
		assert.Contains(t, captured, "099")
		assert.NotContains(t, captured, "100")
	})

	t.Run("a failed call", func(t *testing.T) {
		client := &fakeEnqueueClient{}
		require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
			ToolName: "send_invoice", Error: errors.New("boom"),
			InputResponses: map[string]any{"confirm": map[string]any{"action": "accept"}},
		}))
		require.Len(t, client.messages, 2)
		assert.Equal(t, map[string]any{"confirm": map[string]any{"action": "accept"}},
			requireCapture(t, client.messages[0]).Properties["$mcp_input_responses"])
	})
}

type panickingMarshaler struct{}

func (panickingMarshaler) MarshalJSON() ([]byte, error) { panic("cannot encode") }

func TestCaptureInputRequiredToleratesOddInput(t *testing.T) {
	cycle := map[string]any{}
	cycle["self"] = cycle
	for name, odd := range map[string]any{
		"a string":      "elicitation/create",
		"a list":        []any{"a"},
		"a number":      1,
		"a func":        func() {},
		"a channel":     make(chan int),
		"broken JSON":   json.RawMessage(`{"a":`),
		"JSON null":     json.RawMessage(`null`),
		"a panic":       panickingMarshaler{},
		"a nil map":     map[string]any(nil),
		"a nil pointer": (*InputRequired)(nil),
	} {
		t.Run(name, func(t *testing.T) {
			round := captureRound(t, InputRequired{InputRequests: odd, InputResponses: odd})
			assert.Equal(t, map[string]any{}, round.Properties["$mcp_input_requests"])
			assertSerializedProperty(t, round, "$mcp_input_request_methods", []any{})
			assert.NotContains(t, round.Properties, "$mcp_input_responses")

			call := captureCall(t, ToolCall{InputResponses: odd})
			assert.NotContains(t, call.Properties, "$mcp_input_responses")
		})
	}

	t.Run("one unreadable request keeps the others", func(t *testing.T) {
		round := captureRound(t, InputRequired{InputRequests: map[string]any{
			"cycle": cycle, "chan": make(chan int), "panic": panickingMarshaler{}, "text": "x",
			"params": map[string]any{"method": 7, "params": "x"},
			"ok":     map[string]any{"method": "roots/list"},
		}})
		assert.Equal(t, map[string]any{
			"cycle": map[string]any{}, "chan": map[string]any{}, "panic": map[string]any{}, "text": map[string]any{},
			"params": map[string]any{}, "ok": map[string]any{"method": "roots/list"},
		}, round.Properties["$mcp_input_requests"])
		assertSerializedProperty(t, round, "$mcp_input_request_methods", []any{"roots/list"})
	})
}

func TestCaptureInputRequiredStaysBounded(t *testing.T) {
	eventSize := func(t *testing.T, capture posthog.Capture) int {
		t.Helper()
		size, err := messageSize(capture)
		require.NoError(t, err)
		return size
	}
	long := strings.Repeat("word ", 6_000)

	t.Run("the requests shrink with the parameters, keeping their start", func(t *testing.T) {
		requests := map[string]any{}
		for i := 0; i < 8; i++ {
			requests[fmt.Sprint(i)] = elicitation(map[string]any{"mode": "form", "note": long})
		}
		capture := captureRound(t, InputRequired{
			EventContext:  EventContext{Properties: posthog.Properties{"team": "a"}},
			Parameters:    map[string]any{"a": long},
			InputRequests: requests,
		})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		params := capture.Properties["$mcp_input_requests"].(map[string]any)["0"].(map[string]any)["params"].(map[string]any)
		for _, shrunk := range []any{params["note"], capture.Properties["$mcp_parameters"].(map[string]any)["a"]} {
			assert.Equal(t, long[:4_093]+"...", shrunk)
		}
		assert.Equal(t, "form", params["mode"])
		assert.Equal(t, "a", capture.Properties["team"])
	})

	t.Run("requests that are still too large keep their kind, and the parameters go", func(t *testing.T) {
		requests := map[string]any{}
		for i := 0; i < 90; i++ {
			note := map[string]any{"mode": "form"}
			for j := 0; j < 10; j++ {
				note[fmt.Sprint("note", j)] = long[:800]
			}
			requests[fmt.Sprint(i)] = elicitation(note)
		}
		capture := captureRound(t, InputRequired{
			EventContext: EventContext{Properties: posthog.Properties{"team": "a"}}, Parameters: map[string]any{"a": "b"}, InputRequests: requests,
		})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		require.Len(t, capture.Properties["$mcp_input_requests"], 90)
		assert.Equal(t, elicitation(map[string]any{"mode": "form"}), capture.Properties["$mcp_input_requests"].(map[string]any)["0"])
		assert.NotContains(t, capture.Properties, "$mcp_parameters")
		assert.Equal(t, "a", capture.Properties["team"])
	})

	t.Run("100 answers under long ids fit", func(t *testing.T) {
		responses := map[string]any{}
		for i := 0; i < 100; i++ {
			responses[fmt.Sprintf("%03d%s", i, strings.Repeat("k", 2_000))] = map[string]any{"action": "accept"}
		}
		for name, capture := range map[string]posthog.Capture{
			"call":  captureCall(t, ToolCall{InputResponses: responses}),
			"round": captureRound(t, InputRequired{InputResponses: responses}),
		} {
			assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes, name)
			require.Len(t, capture.Properties["$mcp_input_responses"], 100, name)
			for id, choice := range capture.Properties["$mcp_input_responses"].(map[string]any) {
				require.Len(t, id, 256, name)
				require.Equal(t, map[string]any{"action": "accept"}, choice, name)
			}
		}
	})

	t.Run("requests over the input limit keep their kind", func(t *testing.T) {
		capture := captureRound(t, InputRequired{InputRequests: map[string]any{
			"ask": elicitation(map[string]any{"mode": "form", "message": strings.Repeat("x ", maxNormalizeBytes)}),
		}})
		assert.Equal(t, map[string]any{"ask": elicitation(map[string]any{"mode": "form"})}, capture.Properties["$mcp_input_requests"])
		assertSerializedProperty(t, capture, "$mcp_input_request_methods", []any{"elicitation/create"})
	})

	t.Run("nothing a round carries drops the event, a method, or a choice", func(t *testing.T) {
		requests, responses := map[string]any{}, map[string]any{}
		for i := 0; i < 100; i++ {
			// A control character takes six bytes of JSON.
			id := fmt.Sprintf("%03d%s", i, strings.Repeat("\x01", 252))
			requests[id] = map[string]any{"method": "custom/" + strings.Repeat("\x01", 240), "params": map[string]any{"a": long}}
			responses[id] = map[string]any{"action": "accept"}
		}
		round := captureRound(t, InputRequired{InputRequests: requests, InputResponses: responses})
		call := captureCall(t, ToolCall{InputResponses: responses})

		assert.LessOrEqual(t, eventSize(t, round), maxEventBytes)
		assert.LessOrEqual(t, eventSize(t, call), maxEventBytes)
		require.Len(t, round.Properties["$mcp_input_requests"], 100)
		for _, request := range round.Properties["$mcp_input_requests"].(map[string]any) {
			require.True(t, strings.HasPrefix(request.(map[string]any)["method"].(string), "custom/"))
		}
		require.Len(t, round.Properties["$mcp_input_request_methods"], 100)
		for _, capture := range []posthog.Capture{round, call} {
			require.Len(t, capture.Properties["$mcp_input_responses"], 100)
			for _, choice := range capture.Properties["$mcp_input_responses"].(map[string]any) {
				require.Equal(t, map[string]any{"action": "accept"}, choice)
			}
		}
	})
}

func TestCaptureInputRequiredCarriesParametersPropertiesAndOptions(t *testing.T) {
	parameters := map[string]any{"request": map[string]any{"method": "tools/call", "params": map[string]any{
		"name": "send_invoice", "arguments": map[string]any{"invoice_id": json.Number("42"), "api_key": "sk-live-123"},
	}}}
	capture := captureRound(t, InputRequired{
		EventContext: EventContext{
			DistinctID:   "user_1",
			Properties:   posthog.Properties{"team": "billing"},
			EventOptions: posthog.Options{"cookieless_mode": true},
		},
		Duration:   3 * time.Millisecond,
		Parameters: parameters,
	})

	assert.Equal(t, map[string]any{"request": map[string]any{"method": "tools/call", "params": map[string]any{
		"name": "send_invoice", "arguments": map[string]any{"invoice_id": json.Number("42"), "api_key": "[redacted]"},
	}}}, capture.Properties["$mcp_parameters"])
	assert.Equal(t, "billing", capture.Properties["team"])
	assert.Equal(t, posthog.Options{"cookieless_mode": true}, capture.Options)
}

// A client picks the ids of its answers, and can make them collide when they are
// cut, but no question or choice is ever lost.
func TestCaptureNumbersIDsThatCollideWhenCut(t *testing.T) {
	requests, responses := map[string]any{}, map[string]any{}
	for i := 0; i < 100; i++ {
		id := "confirm_delete_of_production_" + strings.Repeat("\x01", 200) + fmt.Sprintf("%02d", i)
		requests[id] = map[string]any{"method": "elicitation/create"}
		responses[id] = map[string]any{"action": "accept"}
	}
	round := captureRound(t, InputRequired{InputRequests: requests, InputResponses: responses})
	call := captureCall(t, ToolCall{InputResponses: responses})

	require.Len(t, round.Properties["$mcp_input_request_methods"], 100)
	for _, entries := range []any{
		round.Properties["$mcp_input_requests"], round.Properties["$mcp_input_responses"], call.Properties["$mcp_input_responses"],
	} {
		require.Len(t, entries, 100)
		for id := range entries.(map[string]any) {
			assert.LessOrEqual(t, utf8.RuneCountInString(id), minInputName)
			assert.True(t, strings.HasPrefix(id, "confirm_delete_of_product"), id)
		}
	}
	ids := round.Properties["$mcp_input_requests"].(map[string]any)
	assert.Contains(t, ids, "confirm_delete_of_production_...", "the first keeps its cut")
	assert.Contains(t, ids, "confirm_delete_of_producti...100", "the last gets a number")
}

type elicitResult struct {
	Action  string `json:"action"`
	Content any    `json:"content,omitempty"`
}

type titledAction struct {
	Action string `json:"Action"`
}

type selfEncodingAnswer struct{ Action string }

func (selfEncodingAnswer) MarshalJSON() ([]byte, error) { return []byte(`{"action":"decline"}`), nil }

// What the user answered can be large, so an answer whose action can be read
// directly is never encoded, and gives what encoding would.
func TestCaptureReadsTheActionWithoutEncodingTheAnswer(t *testing.T) {
	never := panicOnEncode{t}
	responses := map[string]any{
		"a_object":      map[string]any{"action": "accept", "content": never},
		"b_struct":      elicitResult{Action: "decline", Content: never},
		"c_pointer":     &elicitResult{Action: "cancel", Content: never},
		"d_nil":         (*elicitResult)(nil),
		"e_other_name":  titledAction{Action: "accept"},
		"f_encodes":     selfEncodingAnswer{Action: "accept"},
		"g_not_choice":  &elicitResult{Action: "Accept", Content: never},
		"h_no_action":   struct{ Roots []string }{[]string{"file:///home"}},
		"i_action_text": map[string]any{"action": 7},
	}

	capture := captureCall(t, ToolCall{InputResponses: responses})

	assert.Equal(t, map[string]any{
		"a_object":      map[string]any{"action": "accept"},
		"b_struct":      map[string]any{"action": "decline"},
		"c_pointer":     map[string]any{"action": "cancel"},
		"d_nil":         map[string]any{},
		"e_other_name":  map[string]any{},
		"f_encodes":     map[string]any{"action": "decline"},
		"g_not_choice":  map[string]any{},
		"h_no_action":   map[string]any{},
		"i_action_text": map[string]any{},
	}, capture.Properties["$mcp_input_responses"])
}

type samplingRequest struct {
	Method string `json:"method"`
	Params any    `json:"params"`
}

// A request whose content is not kept, such as a sampling prompt, is never
// encoded, and neither is any request once those encoded pass the input limit.
func TestCaptureReadsARequestsKindWithoutEncodingIt(t *testing.T) {
	never := panicOnEncode{t}
	large := strings.Repeat("x", maxNormalizeBytes/2+1)

	round := captureRound(t, InputRequired{InputRequests: map[string]any{
		"a_sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{"systemPrompt": never}},
		"b_struct": &samplingRequest{Method: "roots/list", Params: never},
		"c_odd":    map[string]any{"method": 7, "params": never},
		"d_form":   elicitation(map[string]any{"mode": "form", "message": "Send it?"}),
	}})
	assert.Equal(t, map[string]any{
		"a_sample": map[string]any{"method": "sampling/createMessage"},
		"b_struct": map[string]any{"method": "roots/list"},
		"c_odd":    map[string]any{},
		"d_form":   elicitation(map[string]any{"mode": "form", "message": "Send it?"}),
	}, round.Properties["$mcp_input_requests"])

	omitted := captureRound(t, InputRequired{OmitRequestContent: true, InputRequests: map[string]any{
		"auth": elicitation(map[string]any{"mode": "url", "url": never}),
	}})
	assert.Equal(t, map[string]any{"auth": elicitation(map[string]any{"mode": "url"})}, omitted.Properties["$mcp_input_requests"])

	overLimit := captureRound(t, InputRequired{InputRequests: map[string]any{
		"a": elicitation(map[string]any{"mode": "form", "note": large}),
		"b": elicitation(map[string]any{"mode": "form", "note": large}),
		"c": elicitation(map[string]any{"mode": "form", "note": never}),
	}})
	assert.Equal(t, map[string]any{
		"a": elicitation(map[string]any{"mode": "form"}),
		"b": elicitation(map[string]any{"mode": "form"}),
		"c": elicitation(map[string]any{"mode": "form"}),
	}, overLimit.Properties["$mcp_input_requests"])
}
