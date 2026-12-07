package posthogmcpsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const opaqueState = "opaque-state"

func withRequestState(t *testing.T, result *mcpsdk.CallToolResult) *mcpsdk.CallToolResult {
	t.Helper()
	state := reflect.ValueOf(result).Elem().FieldByName("RequestState")
	if !state.IsValid() {
		t.Skip("this go-sdk has no request state")
	}
	state.SetString(opaqueState)
	return result
}

func answeredIDs(t *testing.T, req *mcpsdk.CallToolRequest) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(inputResponses(req.Params))
	require.NoError(t, err)
	var answers map[string]any
	require.NoError(t, json.Unmarshal(encoded, &answers))
	return answers
}

// addInvoiceTool adds a tool that asks under each id in turn, then completes.
func addInvoiceTool(t *testing.T, server *mcpsdk.Server, ids ...string) {
	t.Helper()
	inputRequired(t, nil)
	server.AddTool(
		&mcpsdk.Tool{Name: "send_invoice", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			next := 0
			answers := answeredIDs(t, req)
			for i, id := range ids {
				if _, answered := answers[id]; answered {
					next = i + 1
				}
			}
			if next == len(ids) {
				return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "sent"}}}, nil
			}
			return withRequestState(t, inputRequired(t, map[string]any{
				ids[next]: &mcpsdk.ElicitParams{
					Meta:    mcpsdk.Meta{"trace": "trace-1"},
					Message: "Send the invoice to ada@example.com?",
					RequestedSchema: map[string]any{
						"type": "object", "properties": map[string]any{"note": map[string]any{"type": "string", "default": "pre-filled for Ada"}},
					},
				},
			})), nil
		},
	)
}

func acceptWithNote(*mcpsdk.ElicitRequest) *mcpsdk.ElicitResult {
	return &mcpsdk.ElicitResult{Action: "accept", Content: map[string]any{"note": "Ada Lovelace, 12 Baker Street"}}
}

func (q *fakeQueue) serialized(t *testing.T) string {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	encoded, err := json.Marshal(q.messages)
	require.NoError(t, err)
	return string(encoded)
}

func asJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

func TestInstrumentRecordsWhatARoundAsksAndWhatTheUserChose(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	addInvoiceTool(t, server, "confirm")
	client := connectClient(t, server, clientOptions{protocol: latestProtocol, elicit: acceptWithNote})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{
		Name: "send_invoice", Arguments: map[string]any{"invoice_id": 42, "context": "Sending the invoice"},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"$mcp_input_required", "$mcp_tool_call"}, queue.eventNames())
	round := queue.captures("$mcp_input_required")[0].Properties
	assert.JSONEq(t, `{"confirm":{"method":"elicitation/create","params":{
		"mode":"form","message":"Send the invoice to [redacted]?",
		"requestedSchema":{"type":"object","properties":{"note":{"type":"string"}}}
	}}}`, asJSON(t, round["$mcp_input_requests"]))
	parameters := `{"request":{"method":"tools/call","params":{"name":"send_invoice","arguments":{"invoice_id":42}}}}`
	assert.JSONEq(t, parameters, asJSON(t, round["$mcp_parameters"]))
	assert.NotContains(t, round, "$mcp_input_responses")

	call := queue.onlyToolCall(t)
	assert.JSONEq(t, parameters, asJSON(t, call["$mcp_parameters"]))
	assert.JSONEq(t, `{"confirm":{"action":"accept"}}`, asJSON(t, call["$mcp_input_responses"]))
	sent := queue.serialized(t)
	for _, private := range []string{opaqueState, "Baker Street", "ada@example.com", "trace-1", "pre-filled"} {
		assert.NotContains(t, sent, private)
	}
}

func TestInstrumentRecordsTheFirstChoiceOnASecondRound(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	addInvoiceTool(t, server, "confirm", "type_name")
	client := connectClient(t, server, clientOptions{protocol: latestProtocol, elicit: acceptWithNote})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "send_invoice"})
	require.NoError(t, err)

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 2)
	assert.Contains(t, rounds[0].Properties["$mcp_input_requests"], "confirm")
	assert.NotContains(t, rounds[0].Properties, "$mcp_input_responses")
	assert.Contains(t, rounds[1].Properties["$mcp_input_requests"], "type_name")
	assert.JSONEq(t, `{"confirm":{"action":"accept"}}`, asJSON(t, rounds[1].Properties["$mcp_input_responses"]))
	assert.JSONEq(t, `{"type_name":{"action":"accept"}}`, asJSON(t, queue.onlyToolCall(t)["$mcp_input_responses"]))
}

// On go-sdk v1.9 a round can carry only a request state. Earlier versions send
// the same result as a complete one.
func TestInstrumentRecordsARoundWithOnlyARequestState(t *testing.T) {
	queue := &fakeQueue{}
	server := newSessionlessServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	server.AddTool(&mcpsdk.Tool{Name: "deploy", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return withRequestState(t, &mcpsdk.CallToolResult{}), nil
		})
	client := connectClient(t, server, clientOptions{protocol: latestProtocol, manualRetry: true})

	result, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy"})
	require.NoError(t, err)

	assert.NotContains(t, queue.serialized(t), opaqueState)
	if !needsInput(result) {
		assert.Equal(t, []string{"$mcp_tool_call"}, queue.eventNames())
		return
	}
	assert.Equal(t, []string{"$mcp_input_required"}, queue.eventNames())
	round := queue.captures("$mcp_input_required")[0].Properties
	assert.JSONEq(t, `{}`, asJSON(t, round["$mcp_input_requests"]))
	assert.JSONEq(t, `[]`, asJSON(t, round["$mcp_input_request_methods"]))
}

func TestCapturedResponseNeverHoldsTheRequestState(t *testing.T) {
	result := withRequestState(t, &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "sent"}}})

	captured := asJSON(t, capturedResponse(result))

	assert.NotContains(t, captured, opaqueState)
	assert.Contains(t, captured, "sent")
	assert.Equal(t, opaqueState, requestState(result), "the client still gets it")
	assert.Nil(t, capturedResponse(inputRequired(t, map[string]any{"ask": &mcpsdk.ElicitParams{Message: "Again?"}})), "a round is no response")
}

func TestInstrumentKeepsOnlyTheMethodOfASamplingRequest(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue))
	addAskingTool(t, server, map[string]any{
		"draft": &mcpsdk.CreateMessageParams{
			SystemPrompt: "Reply to Ada Lovelace", MaxTokens: 10,
			Messages: []*mcpsdk.SamplingMessage{{Role: "user", Content: &mcpsdk.TextContent{Text: "for Ada Lovelace"}}},
		},
		"roots": &mcpsdk.ListRootsParams{},
	})
	client := connectClient(t, server, clientOptions{protocol: latestProtocol, manualRetry: true})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy"})
	require.NoError(t, err)

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 1)
	assert.JSONEq(t, `{"draft":{"method":"sampling/createMessage"},"roots":{"method":"roots/list"}}`, asJSON(t, rounds[0].Properties["$mcp_input_requests"]))
	assert.NotContains(t, queue.serialized(t), "Ada Lovelace")
}

func TestInputResponsesOfARequest(t *testing.T) {
	params := &mcpsdk.CallToolParamsRaw{}
	field := reflect.ValueOf(params).Elem().FieldByName("InputResponses")
	if !field.IsValid() {
		t.Skip("this go-sdk has no input responses")
	}
	assert.Nil(t, inputResponses(params), "a request without answers")
	require.NoError(t, json.Unmarshal([]byte(`{"name":"deploy","inputResponses":{}}`), params))
	assert.Equal(t, 0, reflect.ValueOf(inputResponses(params)).Len(), "a request with an empty answers object")
}

func TestInstrumentRecordsADeclineOnAFailedRetry(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	server.AddTool(&mcpsdk.Tool{Name: "send_invoice", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			if len(answeredIDs(t, req)) > 0 {
				return nil, errors.New("the user declined")
			}
			return inputRequired(t, map[string]any{"confirm": &mcpsdk.ElicitParams{Message: "Send it?"}}), nil
		})
	client := connectClient(t, server, clientOptions{protocol: latestProtocol, elicit: func(*mcpsdk.ElicitRequest) *mcpsdk.ElicitResult {
		return &mcpsdk.ElicitResult{Action: "decline"}
	}})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "send_invoice"})
	require.Error(t, err)

	call := queue.onlyToolCall(t)
	assert.Equal(t, true, call["$mcp_is_error"])
	assert.JSONEq(t, `{"confirm":{"action":"decline"}}`, asJSON(t, call["$mcp_input_responses"]))
}

func TestInstrumentRoundFollowsTheCaptureOptions(t *testing.T) {
	for _, test := range []struct {
		name           string
		options        []Option
		wantRequests   string
		wantParameters bool
	}{
		{
			name:           "responses off keep what kind of input the round asks for",
			options:        []Option{WithCaptureResponses(false)},
			wantRequests:   `{"auth":{"method":"elicitation/create","params":{"mode":"url"}}}`,
			wantParameters: true,
		},
		{
			name:    "parameters off",
			options: []Option{WithCaptureParameters(false)},
			wantRequests: `{"auth":{"method":"elicitation/create","params":{"mode":"url",
				"message":"Connect your account","url":"https://auth.example.com/start"}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			server := newServer()
			Instrument(server, posthogmcp.New(queue), test.options...)
			addAskingTool(t, server, map[string]any{"auth": &mcpsdk.ElicitParams{
				Mode: "url", Message: "Connect your account", URL: "https://auth.example.com/start",
			}})
			client := connectClient(t, server, clientOptions{protocol: latestProtocol, manualRetry: true})

			_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy"})
			require.NoError(t, err)

			rounds := queue.captures("$mcp_input_required")
			require.Len(t, rounds, 1)
			assert.JSONEq(t, test.wantRequests, asJSON(t, rounds[0].Properties["$mcp_input_requests"]))
			assert.Equal(t, test.wantParameters, rounds[0].Properties["$mcp_parameters"] != nil)
		})
	}
}

func TestInstrumentRoundGetsTheHostsPropertiesAndEventOptions(t *testing.T) {
	for _, test := range []struct {
		name         string
		err          error
		wantProperty any
		wantOptions  posthog.Options
		wantReported int
	}{
		{
			name:         "resolved",
			wantProperty: "billing",
			wantOptions:  posthog.Options{"cookieless_mode": true, "process_person_profile": false},
		},
		{
			name:         "a resolver that fails is reported and adds nothing",
			err:          errors.New("no request context"),
			wantOptions:  posthog.Options{"process_person_profile": false},
			wantReported: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			var mu sync.Mutex
			var reported []error
			var asked []bool
			server := newServer()
			Instrument(server, posthogmcp.New(queue),
				WithProperties(func(_ context.Context, req *mcpsdk.CallToolRequest, result *mcpsdk.CallToolResult, err error) (posthog.Properties, error) {
					asked = append(asked, req.Params.Name == "deploy" && asksForInput(result) && err == nil)
					return posthog.Properties{"team": "billing"}, test.err
				}),
				WithEventOptions(func(context.Context, *mcpsdk.CallToolRequest, *mcpsdk.CallToolResult, error) (posthog.Options, error) {
					return posthog.Options{"cookieless_mode": true}, test.err
				}),
				WithErrorHandler(func(_ context.Context, err error) {
					mu.Lock()
					defer mu.Unlock()
					reported = append(reported, err)
				}))
			addAskingTool(t, server, map[string]any{"confirm": &mcpsdk.ElicitParams{Message: "Deploy?"}})
			client := connectClient(t, server, clientOptions{protocol: latestProtocol, manualRetry: true})

			_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy"})
			require.NoError(t, err)

			rounds := queue.captures("$mcp_input_required")
			require.Len(t, rounds, 1)
			assert.Equal(t, test.wantProperty, rounds[0].Properties["team"])
			assert.Equal(t, test.wantOptions, rounds[0].Options)
			assert.Equal(t, []bool{true}, asked, "the resolver sees the round")
			mu.Lock()
			defer mu.Unlock()
			assert.Len(t, reported, test.wantReported)
		})
	}
}

// A client of an earlier revision never gets the round. go-sdk asks it
// directly, and answers the call with an error when it cannot.
func TestInstrumentLegacyClientThatCannotAnswerIsAFailedCall(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	addInvoiceTool(t, server, "confirm")
	client := connectClient(t, server, clientOptions{protocol: legacyProtocol, cannotElicit: true})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "send_invoice"})
	require.Error(t, err)

	assert.Equal(t, []string{"$mcp_tool_call", "$exception"}, queue.eventNames())
	call := queue.onlyToolCall(t)
	assert.Equal(t, true, call["$mcp_is_error"])
	assert.Equal(t, "input_required", call["$mcp_error_type"])
	assert.NotContains(t, call, "$mcp_input_responses")
	assert.NotContains(t, queue.serialized(t), opaqueState)
}

func TestInstrumentLabelsOnlyALegacyClientsFailureInputRequired(t *testing.T) {
	for _, protocol := range []string{legacyProtocol, latestProtocol} {
		for message, fromTheShim := range map[string]bool{
			`multi-round-trip: fulfilling input request "confirm": client does not support elicitation`: true,
			"multi-round-trip: exceeded maximum retries (10)":                                           true,
			`multi round-trip: fulfilling input request "confirm": declined`:                            false,
			"multi-round-trip: unsupported params type *mcp.CallToolParams":                             false,
			"upstream": false,
		} {
			t.Run(fmt.Sprint(protocol, " ", message), func(t *testing.T) {
				queue := &fakeQueue{}
				server := newServer()
				Instrument(server, posthogmcp.New(queue))
				server.AddTool(&mcpsdk.Tool{Name: "deploy", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
						return nil, errors.New(message)
					})

				hasRounds := reflect.ValueOf(&mcpsdk.CallToolResult{}).Elem().FieldByName("InputRequests").IsValid()
				client := clientOptions{protocol: protocol}
				if !hasRounds {
					// A go-sdk without rounds speaks only the earlier revision.
					if protocol != legacyProtocol {
						t.Skip("this go-sdk has no multi round-trip clients")
					}
					client.protocol = ""
				}
				_, err := connectClient(t, server, client).CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy"})
				require.Error(t, err)

				want := protocol == legacyProtocol && fromTheShim && hasRounds
				assert.Equal(t, want, queue.onlyToolCall(t)["$mcp_error_type"] == "input_required")
			})
		}
	}
}

// go-sdk calls the handler again itself for a legacy client, so the request
// the client sent carries no answers.
func TestInstrumentLegacyShimRecordsNoChoice(t *testing.T) {
	queue := &fakeQueue{}
	server := newServer()
	Instrument(server, posthogmcp.New(queue), WithServerInfo("test-server", "1.0.0"))
	addInvoiceTool(t, server, "confirm")
	client := connectClient(t, server, clientOptions{protocol: legacyProtocol, elicit: acceptWithNote})

	_, err := client.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "send_invoice"})
	require.NoError(t, err)

	assert.Equal(t, []string{"$mcp_tool_call"}, queue.eventNames())
	call := queue.onlyToolCall(t)
	assert.Equal(t, false, call["$mcp_is_error"])
	assert.NotContains(t, call, "$mcp_input_responses")
	sent := queue.serialized(t)
	assert.NotContains(t, sent, opaqueState)
	assert.NotContains(t, sent, "Baker Street")
}

func TestCaptureToolCallDropsARoundOfThisSDK(t *testing.T) {
	queue := &fakeQueue{}
	round := withRequestState(t, inputRequired(t, map[string]any{"confirm": &mcpsdk.ElicitParams{Message: "Deploy?"}}))

	require.NoError(t, posthogmcp.New(queue).CaptureToolCall(t.Context(), posthogmcp.ToolCall{ToolName: "deploy", Response: round}))

	assert.Empty(t, queue.eventNames())
}
