package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
			requests: json.RawMessage(`{"ask":{"method":"sampling/createMessage","params":{"maxTokens":9007199254740993}}}`),
			want: map[string]any{"ask": map[string]any{
				"method": "sampling/createMessage", "params": map[string]any{"maxTokens": json.Number("9007199254740993")},
			}},
			wantMethods: []any{"sampling/createMessage"},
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
			name:    "a message on a request that is not an elicitation",
			request: map[string]any{"method": "custom/ask", "params": map[string]any{"message": "For ada@example.com?"}},
			want:    map[string]any{"method": "custom/ask", "params": map[string]any{"message": "For [redacted]?"}},
		},
		{
			name: "only the message gets the personal data pass",
			request: map[string]any{"method": "sampling/createMessage", "params": map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "Write to ada@example.com"}},
			}},
			want: map[string]any{"method": "sampling/createMessage", "params": map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "Write to ada@example.com"}},
			}},
		},
		{
			name: "credentials in a URL-mode url",
			request: elicitation(map[string]any{
				"mode": "url", "elicitationId": "el-1", "url": "https://svc:hunter2@internal.test/ask?token=abc",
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
			name:    "a credential in the method that a cut would split",
			request: map[string]any{"method": "custom://user:" + longPassword + "@host"},
			absent:  []string{"user:ppp"},
		},
		{
			name:    "a message longer than the limit",
			request: elicitation(map[string]any{"message": strings.Repeat("a ", 20_000) + "ada@example.com"}),
			want:    elicitation(map[string]any{"message": strings.Repeat("a ", 20_000)[:maxStringBytes-3] + "..."}),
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

	t.Run("a request id", func(t *testing.T) {
		capture := captureRound(t, InputRequired{InputRequests: map[string]any{
			"https://x.test/?token=abc123": map[string]any{"method": "roots/list"},
			strings.Repeat("k", 300):       map[string]any{"method": "roots/list"},
		}})
		sent := serialized(t, capture)
		assert.NotContains(t, sent, "abc123")
		assert.Contains(t, capture.Properties["$mcp_input_requests"], strings.Repeat("k", 253)+"...")
	})
}

func TestCaptureKeepsARoundUnderAnIDThatNamesACredential(t *testing.T) {
	capture := captureRound(t, InputRequired{
		InputRequests:  map[string]any{"password": elicitation(map[string]any{"mode": "form"})},
		InputResponses: map[string]any{"authorization": map[string]any{"action": "accept"}},
	})

	assert.Equal(t, map[string]any{"password": elicitation(map[string]any{"mode": "form"})}, capture.Properties["$mcp_input_requests"])
	assert.Equal(t, map[string]any{"authorization": map[string]any{"action": "accept"}}, capture.Properties["$mcp_input_responses"])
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
				"mode": "url", "elicitationId": "el-1", "message": "Connect your account", "url": "https://auth.example.com/start",
			}),
			"bare":   elicitation(map[string]any{"message": "No mode"}),
			"sample": map[string]any{"method": "sampling/createMessage", "params": map[string]any{"mode": "x", "systemPrompt": "secret plan"}},
		},
	})

	assert.Equal(t, map[string]any{
		"auth":   elicitation(map[string]any{"mode": "url", "elicitationId": "el-1"}),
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
		{"an action that is not a choice is redacted and cut", map[string]any{"ask": map[string]any{"action": "ada@example.com " + strings.Repeat("x ", 300)}},
			map[string]any{"ask": map[string]any{"action": ("[redacted] " + strings.Repeat("x ", 300))[:253] + "..."}}},
		{"no answers", map[string]any{}, nil},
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

	t.Run("parameters shrink before the requests", func(t *testing.T) {
		capture := captureRound(t, InputRequired{
			Parameters:    map[string]any{"a": long, "b": long, "c": long, "d": long},
			InputRequests: map[string]any{"ask": elicitation(map[string]any{"message": long})},
		})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		assert.NotContains(t, capture.Properties, "$mcp_parameters")
		assert.Equal(t, map[string]any{"ask": elicitation(map[string]any{"message": long})}, capture.Properties["$mcp_input_requests"])
	})

	t.Run("long strings in the requests are cut, keeping their start", func(t *testing.T) {
		requests := map[string]any{}
		for i := 0; i < 8; i++ {
			requests[fmt.Sprint(i)] = elicitation(map[string]any{"mode": "form", "message": long})
		}
		capture := captureRound(t, InputRequired{EventContext: EventContext{Properties: posthog.Properties{"team": "a"}}, InputRequests: requests})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		request := capture.Properties["$mcp_input_requests"].(map[string]any)["0"].(map[string]any)
		message := request["params"].(map[string]any)["message"].(string)
		assert.True(t, strings.HasPrefix(message, "word word"))
		assert.Len(t, message, shrunkRequestBytes)
		assert.Equal(t, "a", capture.Properties["team"])
	})

	t.Run("requests that are still too large keep their kind", func(t *testing.T) {
		requests := map[string]any{}
		for i := 0; i < 90; i++ {
			requests[fmt.Sprint(i)] = elicitation(map[string]any{"mode": "form", "message": long[:5_000], "note": long[:5_000]})
		}
		capture := captureRound(t, InputRequired{InputRequests: requests})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		assert.Equal(t, elicitation(map[string]any{"mode": "form"}), capture.Properties["$mcp_input_requests"].(map[string]any)["0"])
	})

	t.Run("requests over the input limit keep their kind", func(t *testing.T) {
		capture := captureRound(t, InputRequired{InputRequests: map[string]any{
			"ask": elicitation(map[string]any{"mode": "form", "message": strings.Repeat("x ", maxNormalizeBytes)}),
		}})
		assert.Equal(t, map[string]any{"ask": elicitation(map[string]any{"mode": "form"})}, capture.Properties["$mcp_input_requests"])
		assertSerializedProperty(t, capture, "$mcp_input_request_methods", []any{"elicitation/create"})
	})

	t.Run("nothing a round carries drops the event", func(t *testing.T) {
		requests, responses := map[string]any{}, map[string]any{}
		for i := 0; i < 100; i++ {
			id := fmt.Sprintf("%03d%s", i, strings.Repeat("\x01", 252))
			requests[id] = elicitation(map[string]any{"mode": "form"})
			responses[id] = map[string]any{"action": "accept"}
		}
		capture := captureRound(t, InputRequired{InputRequests: requests, InputResponses: responses})
		assert.LessOrEqual(t, eventSize(t, capture), maxEventBytes)
		assert.Equal(t, map[string]any{}, capture.Properties["$mcp_input_requests"])

		call := captureCall(t, ToolCall{InputResponses: responses})
		assert.LessOrEqual(t, eventSize(t, call), maxEventBytes)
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
