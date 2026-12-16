package posthogmcpgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	legacyProtocol = "2025-11-25"
	latestProtocol = "2026-07-28"
	opaqueState    = "opaque-state"
)

func (q *fakeQueue) captures(event string) []posthog.Capture {
	q.mu.Lock()
	defer q.mu.Unlock()
	var captures []posthog.Capture
	for _, message := range q.messages {
		if capture, ok := message.(posthog.Capture); ok && capture.Event == event {
			captures = append(captures, capture)
		}
	}
	return captures
}

func (q *fakeQueue) eventNames() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var names []string
	for _, message := range q.messages {
		switch message := message.(type) {
		case posthog.Capture:
			names = append(names, message.Event)
		case posthog.Exception:
			names = append(names, "$exception")
		}
	}
	return names
}

// The multi round-trip API exists from mcp-go v1, and the adapter builds
// against v0.58.0, so tests build rounds from JSON and skip on an older mcp-go.
func roundResult(t *testing.T, requests string) *mcp.CallToolResult {
	t.Helper()
	result := &mcp.CallToolResult{}
	if !reflect.ValueOf(result).Elem().FieldByName("InputRequests").IsValid() {
		t.Skip("this mcp-go has no multi round-trip results")
	}
	encoded := `{"resultType":"input_required","content":[],"inputRequests":` + requests + `,"requestState":"` + opaqueState + `"}`
	require.NoError(t, json.Unmarshal([]byte(encoded), result))
	return result
}

func answers(t *testing.T, req mcp.CallToolRequest) map[string]any {
	t.Helper()
	var params struct {
		InputResponses map[string]any `json:"inputResponses"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonString(t, req.Params)), &params))
	return params.InputResponses
}

// askingHandler asks under each id in turn, then completes.
func askingHandler(t *testing.T, ids ...string) server.ToolHandlerFunc {
	rounds := map[string]*mcp.CallToolResult{}
	for _, id := range ids {
		rounds[id] = roundResult(t, `{"`+id+`":{"method":"elicitation/create","params":{
			"mode":"form","message":"Send the invoice to ada@example.com?","_meta":{"trace":"trace-1"},
			"requestedSchema":{"type":"object","properties":{"note":{"type":"string","default":"pre-filled for Ada"}}}}}}`)
	}
	return func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		answered := answers(t, req)
		for i := len(ids) - 1; i >= 0; i-- {
			if _, ok := answered[ids[i]]; !ok {
				continue
			}
			if i == len(ids)-1 {
				return mcp.NewToolResultText("sent"), nil
			}
			return rounds[ids[i+1]], nil
		}
		return rounds[ids[0]], nil
	}
}

func newRoundServer(queue *fakeQueue, handler server.ToolHandlerFunc, hooksReplaced bool, opts ...Option) *server.MCPServer {
	options := []server.ServerOption{server.WithToolCapabilities(true), Instrument(posthogmcp.New(queue), opts...)}
	if hooksReplaced {
		options = append(options, server.WithHooks(&server.Hooks{}))
	}
	s := server.NewMCPServer("invoice-server", "1.2.3", options...)
	s.AddTool(mcp.NewTool("send_invoice", mcp.WithNumber("invoice_id")), handler)
	return s
}

// rpcClient sends raw JSON-RPC, so a test decides what each request carries.
type rpcClient struct {
	t   *testing.T
	url string
}

func newRPCClient(t *testing.T, s *server.MCPServer) *rpcClient {
	t.Helper()
	return &rpcClient{t: t, url: newStreamableHTTPServer(t, s).URL + "/mcp"}
}

func (c *rpcClient) post(method string, params map[string]any, headers map[string]string) string {
	c.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(c.t, err)
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, c.url, bytes.NewReader(body))
	require.NoError(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	require.NoError(c.t, err)
	return string(text)
}

// call sends a tools/call of the 2026-07-28 revision, with answers on a retry.
func (c *rpcClient) call(answers map[string]any) string {
	c.t.Helper()
	return c.callEchoing("", answers)
}

// callEchoing is call with handle as the conversation_id argument, if set.
func (c *rpcClient) callEchoing(handle string, answers map[string]any) string {
	c.t.Helper()
	arguments := map[string]any{"invoice_id": 42, "context": "Sending the invoice", "llm_model": "claude-opus-4-8"}
	if handle != "" {
		arguments[conversationArgument] = handle
	}
	params := map[string]any{
		"name":      "send_invoice",
		"arguments": arguments,
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    latestProtocol,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{}},
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test-client", "version": "2.0.0"},
		},
	}
	if answers != nil {
		params["inputResponses"], params["requestState"] = answers, opaqueState
	}
	return c.post("tools/call", params, map[string]string{
		"Mcp-Protocol-Version": latestProtocol, "Mcp-Method": "tools/call", "Mcp-Name": "send_invoice",
	})
}

// legacyCall sends a tools/call of the 2025-11-25 revision on session.
func legacyCall(t *testing.T, s *server.MCPServer, session server.ClientSession) string {
	t.Helper()
	ctx := s.WithContext(t.Context(), session)
	s.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{
		"protocolVersion":"`+legacyProtocol+`","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`))
	return jsonString(t, s.HandleMessage(ctx, json.RawMessage(
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_invoice"}}`)))
}

// legacySession is a legacy client that cannot be asked for anything.
type legacySession struct{ initialized bool }

func (s *legacySession) SessionID() string { return "legacy-session" }
func (s *legacySession) Initialize()       { s.initialized = true }
func (s *legacySession) Initialized() bool { return s.initialized }
func (s *legacySession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 10)
}

// rootsSession is a legacy client that answers roots/list.
type rootsSession struct{ legacySession }

func (s *rootsSession) ListRoots(context.Context, mcp.ListRootsRequest) (*mcp.ListRootsResult, error) {
	return &mcp.ListRootsResult{Roots: []mcp.Root{{URI: "file:///home/ada", Name: "home"}}}, nil
}

func accept(id string) map[string]any {
	return map[string]any{id: map[string]any{
		"action": "accept", "content": map[string]any{"note": "Ada Lovelace, 12 Baker Street"},
	}}
}

func TestInputRequiredRecordsWhatARoundAsksAndWhatTheUserChose(t *testing.T) {
	for name, hooksReplaced := range map[string]bool{"from the call hooks": false, "from middleware": true} {
		t.Run(name, func(t *testing.T) {
			queue := &fakeQueue{}
			c := newRPCClient(t, newRoundServer(queue, askingHandler(t, "confirm"), hooksReplaced))

			assert.Contains(t, c.call(nil), opaqueState, "the client received the round")
			assert.Contains(t, c.call(accept("confirm")), "sent")

			assert.Equal(t, []string{"$mcp_input_required", "$mcp_tool_call"}, queue.eventNames())
			round := queue.captures("$mcp_input_required")[0].Properties
			assert.Equal(t, "send_invoice", round["$mcp_tool_name"])
			assert.IsType(t, float64(0), round["$mcp_duration_ms"])
			assert.Equal(t, latestProtocol, round["$mcp_protocol_version"])
			assert.NotEmpty(t, round["$session_id"])
			assert.JSONEq(t, `["elicitation/create"]`, jsonString(t, round["$mcp_input_request_methods"]))
			assert.JSONEq(t, `{"confirm":{"method":"elicitation/create","params":{
				"mode":"form","message":"Send the invoice to [redacted]?",
				"requestedSchema":{"type":"object","properties":{"note":{"type":"string"}}}
			}}}`, jsonString(t, round["$mcp_input_requests"]))
			parameters := `{"request":{"method":"tools/call","params":{"name":"send_invoice","arguments":{"invoice_id":42}}}}`
			assert.JSONEq(t, parameters, jsonString(t, round["$mcp_parameters"]))
			assert.NotContains(t, round, "$mcp_input_responses")
			assert.NotContains(t, round, "$mcp_is_error")
			assert.NotContains(t, round, "$mcp_response")

			call := queue.onlyToolCall(t)
			assert.JSONEq(t, parameters, jsonString(t, call["$mcp_parameters"]))
			assert.JSONEq(t, `{"confirm":{"action":"accept"}}`, jsonString(t, call["$mcp_input_responses"]))
			sent := jsonString(t, queue.messages)
			for _, private := range []string{opaqueState, "Baker Street", "ada@example.com", "trace-1", "pre-filled"} {
				assert.NotContains(t, sent, private)
			}
		})
	}
}

func TestInputRequiredRoundCarriesNoConversationHandle(t *testing.T) {
	for name, hooksReplaced := range map[string]bool{"from the call hooks": false, "from middleware": true} {
		t.Run(name, func(t *testing.T) {
			queue := &fakeQueue{}
			c := newRPCClient(t, newRoundServer(queue, askingHandler(t, "confirm"), hooksReplaced))

			round := c.call(nil)
			require.Contains(t, round, opaqueState, "the client received the round")
			assert.NotContains(t, round, conversationArgument, "a round carries no handle")
			assert.Contains(t, c.call(accept("confirm")), `{\"conversation_id\":`, "the final result carries the handle")

			assert.NotContains(t, queue.captures("$mcp_input_required")[0].Properties, "$mcp_conversation_id")
			assert.NotEmpty(t, queue.onlyToolCall(t)["$mcp_conversation_id"])
		})
	}
}

func TestInputRequiredWithAnEchoedHandleSharesTheCallsSession(t *testing.T) {
	for name, hooksReplaced := range map[string]bool{"from the call hooks": false, "from middleware": true} {
		t.Run(name, func(t *testing.T) {
			queue := &fakeQueue{}
			c := newRPCClient(t, newRoundServer(queue, askingHandler(t, "confirm"), hooksReplaced))

			require.Contains(t, c.callEchoing(echoedHandle, nil), opaqueState, "the client received the round")
			c.callEchoing(echoedHandle, accept("confirm"))

			round := queue.captures("$mcp_input_required")[0].Properties
			call := queue.onlyToolCall(t)
			assert.Equal(t, echoedHandle, round["$mcp_conversation_id"])
			assert.Equal(t, "conversation", round["$mcp_session_source"])
			assert.Equal(t, call["$session_id"], round["$session_id"])
		})
	}
}

func TestInputRequiredRecordsTheFirstChoiceOnASecondRound(t *testing.T) {
	queue := &fakeQueue{}
	c := newRPCClient(t, newRoundServer(queue, askingHandler(t, "confirm", "type_name"), false))

	c.call(nil)
	c.call(accept("confirm"))
	assert.Contains(t, c.call(accept("type_name")), "sent")

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 2)
	assert.Contains(t, rounds[0].Properties["$mcp_input_requests"], "confirm")
	assert.NotContains(t, rounds[0].Properties, "$mcp_input_responses")
	assert.Contains(t, rounds[1].Properties["$mcp_input_requests"], "type_name")
	assert.JSONEq(t, `{"confirm":{"action":"accept"}}`, jsonString(t, rounds[1].Properties["$mcp_input_responses"]))
	assert.JSONEq(t, `{"type_name":{"action":"accept"}}`, jsonString(t, queue.onlyToolCall(t)["$mcp_input_responses"]))
}

func TestInputRequiredKeepsOnlyTheMethodOfASamplingRequest(t *testing.T) {
	queue := &fakeQueue{}
	round := roundResult(t, `{"draft":{"method":"sampling/createMessage","params":{
		"systemPrompt":"Reply to Ada Lovelace","maxTokens":10,
		"messages":[{"role":"user","content":{"type":"text","text":"for Ada Lovelace"}}]}},"roots":{"method":"roots/list"}}`)
	newRPCClient(t, newRoundServer(queue, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return round, nil
	}, false)).call(nil)

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 1)
	assert.JSONEq(t, `{"draft":{"method":"sampling/createMessage"},"roots":{"method":"roots/list"}}`, jsonString(t, rounds[0].Properties["$mcp_input_requests"]))
	assert.NotContains(t, jsonString(t, queue.messages), "Ada Lovelace")
}

func TestInputRequiredRecordsAnEmptyAnswersObject(t *testing.T) {
	queue := &fakeQueue{}
	asking := askingHandler(t, "confirm")
	newRPCClient(t, newRoundServer(queue, asking, false)).call(map[string]any{})

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 1)
	assert.JSONEq(t, `{}`, jsonString(t, rounds[0].Properties["$mcp_input_responses"]))
}

func TestInputRequiredRecordsADeclineOnAFailedRetry(t *testing.T) {
	queue := &fakeQueue{}
	asking := askingHandler(t, "confirm")
	c := newRPCClient(t, newRoundServer(queue, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if len(answers(t, req)) > 0 {
			return nil, errors.New("the user declined")
		}
		return asking(ctx, req)
	}, false))

	c.call(nil)
	c.call(map[string]any{"confirm": map[string]any{"action": "decline"}})

	call := queue.onlyToolCall(t)
	assert.Equal(t, true, call["$mcp_is_error"])
	assert.NotEqual(t, "input_required", call["$mcp_error_type"])
	assert.JSONEq(t, `{"confirm":{"action":"decline"}}`, jsonString(t, call["$mcp_input_responses"]))
}

func TestInputRequiredFollowsTheCaptureOptions(t *testing.T) {
	round := roundResult(t, `{"auth":{"method":"elicitation/create","params":{
		"mode":"url","message":"Connect your account","url":"https://auth.example.com/start"}}}`)
	for _, test := range []struct {
		name           string
		option         Option
		wantRequests   string
		wantParameters bool
	}{
		{
			name:           "responses off keep what kind of input the round asks for",
			option:         WithCaptureResponses(false),
			wantRequests:   `{"auth":{"method":"elicitation/create","params":{"mode":"url"}}}`,
			wantParameters: true,
		},
		{
			name:   "parameters off",
			option: WithCaptureParameters(false),
			wantRequests: `{"auth":{"method":"elicitation/create","params":{"mode":"url",
				"message":"Connect your account","url":"https://auth.example.com/start"}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			newRPCClient(t, newRoundServer(queue, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return round, nil
			}, false, test.option)).call(nil)

			rounds := queue.captures("$mcp_input_required")
			require.Len(t, rounds, 1)
			assert.JSONEq(t, test.wantRequests, jsonString(t, rounds[0].Properties["$mcp_input_requests"]))
			assert.Equal(t, test.wantParameters, rounds[0].Properties["$mcp_parameters"] != nil)
		})
	}
}

func TestInputRequiredGetsTheHostsIdentityPropertiesAndEventOptions(t *testing.T) {
	queue := &fakeQueue{}
	var mu sync.Mutex
	var asked []bool
	s := newRoundServer(queue, askingHandler(t, "confirm"), false,
		WithServerInfo("invoice-server", "1.2.3"),
		WithIdentity(func(context.Context, mcp.CallToolRequest) (Identity, error) {
			return Identity{DistinctID: "user-123", Groups: posthog.Groups{"company": "acme"}}, nil
		}),
		WithProperties(func(_ context.Context, _ mcp.CallToolRequest, result *mcp.CallToolResult, _ error) (posthog.Properties, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, asksForInput(result))
			return posthog.Properties{"team": "billing"}, nil
		}),
		WithEventOptions(func(context.Context, mcp.CallToolRequest, *mcp.CallToolResult, error) (posthog.Options, error) {
			return posthog.Options{"cookieless_mode": true}, nil
		}))

	newRPCClient(t, s).call(nil)

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 1)
	assert.Equal(t, "user-123", rounds[0].DistinctId)
	assert.Equal(t, posthog.Groups{"company": "acme"}, rounds[0].Groups)
	assert.Equal(t, posthog.Options{"cookieless_mode": true}, rounds[0].Options)
	assert.Equal(t, "billing", rounds[0].Properties["team"])
	assert.Equal(t, "invoice-server", rounds[0].Properties["$mcp_server_name"])
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []bool{true}, asked, "the resolver sees the round")
}

// A client of an earlier revision never gets the round. mcp-go asks it
// directly, and answers the call with an error when it cannot.
func TestInputRequiredForALegacyClientThatCannotAnswerIsAFailedCall(t *testing.T) {
	queue := &fakeQueue{}
	s := newRoundServer(queue, askingHandler(t, "confirm"), false)

	require.Contains(t, legacyCall(t, s, &legacySession{}), `"error"`)

	assert.Equal(t, []string{"$mcp_tool_call", "$exception"}, queue.eventNames())
	call := queue.onlyToolCall(t)
	assert.Equal(t, true, call["$mcp_is_error"])
	assert.Equal(t, "input_required", call["$mcp_error_type"])
	assert.NotContains(t, jsonString(t, queue.messages), opaqueState)
}

func TestInputRequiredIsNotTheTypeOfAnOrdinaryLegacyFailure(t *testing.T) {
	queue := &fakeQueue{}
	round := roundResult(t, `{}`)
	s := newRoundServer(queue, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return round, errors.New("upstream timeout")
	}, false)

	require.Contains(t, legacyCall(t, s, &legacySession{}), `"error"`)

	assert.NotEqual(t, "input_required", queue.onlyToolCall(t)["$mcp_error_type"])
}

// mcp-go runs the handler again itself for a legacy client, so the call is one
// call and the request the client sent carries no answers.
func TestInputRequiredThatMCPGoFulfilsForALegacyClientIsOneCall(t *testing.T) {
	for name, hooksReplaced := range map[string]bool{"from the call hooks": false, "from middleware": true} {
		t.Run(name, func(t *testing.T) {
			queue := &fakeQueue{}
			round := roundResult(t, `{"roots":{"method":"roots/list"}}`)
			s := newRoundServer(queue, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if len(answers(t, req)) > 0 {
					return mcp.NewToolResultText("sent"), nil
				}
				return round, nil
			}, hooksReplaced)

			require.Contains(t, legacyCall(t, s, &rootsSession{}), "sent")
			assert.Equal(t, []string{"$mcp_tool_call"}, queue.eventNames())
			call := queue.onlyToolCall(t)
			assert.Equal(t, false, call["$mcp_is_error"])
			assert.NotContains(t, call, "$mcp_input_responses")
			assert.NotContains(t, jsonString(t, queue.messages), opaqueState)
		})
	}
}

func TestInputRequiredRoundPassedToCaptureToolCallIsDropped(t *testing.T) {
	queue := &fakeQueue{}
	round := roundResult(t, `{"roots":{"method":"roots/list"}}`)

	require.NoError(t, posthogmcp.New(queue).CaptureToolCall(t.Context(), posthogmcp.ToolCall{ToolName: "deploy", Response: round}))

	assert.Empty(t, queue.eventNames())
}

// mcp-go v1.7.0 takes only a valid date from the first revision with rounds as a
// client that receives them, and handles anything else as a legacy client.
func TestIsRoundRevision(t *testing.T) {
	for version, want := range map[string]bool{
		"2026-07-28":  true,
		"2027-01-01":  true,
		"2025-11-25":  false,
		"":            false,
		"latest":      false,
		"9":           false,
		"2099-13-01":  false,
		"2026-07-28x": false,
	} {
		assert.Equal(t, want, isRoundRevision(version), version)

		req := mcp.CallToolRequest{}
		req.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{"io.modelcontextprotocol/protocolVersion": version}}
		if _, ok := any(req.Params.Meta).(interface{ ProtocolVersion() string }); !ok {
			t.Skip("this mcp-go reads no protocol version from _meta")
		}
		assert.Equal(t, want, receivesRounds(t.Context(), req), version)
	}
}
