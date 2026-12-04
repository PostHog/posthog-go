package posthogmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sdkResult is shaped like an MCP SDK's tool result.
type sdkResult struct {
	InputRequests map[string]any `json:"inputRequests,omitempty"`
	RequestState  string         `json:"requestState,omitempty"`
	needsInput    bool
}

func (r *sdkResult) NeedsInput() bool { return r.needsInput }

type panickingResult struct{}

func (panickingResult) NeedsInput() bool { panic("boom") }

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &output
}

func TestCaptureToolCallGivenARound(t *testing.T) {
	requests := map[string]any{"confirm": elicitation(map[string]any{"message": "For ada@example.com?"})}
	round := map[string]any{"resultType": "input_required", "inputRequests": requests, "requestState": "opaque-state"}
	encoded, err := json.Marshal(round)
	require.NoError(t, err)
	type resultType string
	padded := map[string]any{"resultType": "input_required", "inputRequests": map[string]any{"x": strings.Repeat("x ", maxNormalizeBytes)}}
	oversized, err := json.Marshal(padded)
	require.NoError(t, err)

	for name, response := range map[string]any{
		"a decoded result":              round,
		"a typed result type":           map[string]any{"resultType": resultType("input_required")},
		"raw JSON":                      json.RawMessage(encoded),
		"raw JSON over the limit":       json.RawMessage(oversized),
		"raw JSON with an escaped type": json.RawMessage(`{"resultType":"input_\u0072equired","inputRequests":{"confirm":{"method":"sampling/createMessage"}},"requestState":"opaque-state"}`),
		"a struct": struct {
			ResultType string `json:"resultType"`
		}{"input_required"},
		"an MCP SDK's result":                        &sdkResult{needsInput: true, RequestState: "opaque-state"},
		"an MCP SDK's result it has not labeled yet": &sdkResult{InputRequests: requests, RequestState: "opaque-state"},
	} {
		t.Run(name, func(t *testing.T) {
			output := captureLog(t)
			client := &fakeEnqueueClient{}
			analytics := New(client)

			for i := 0; i < 2; i++ {
				require.NoError(t, analytics.CaptureToolCall(context.Background(), ToolCall{ToolName: "send_invoice", Response: response}))
			}
			assert.Empty(t, client.messages)
			assert.Equal(t, 1, strings.Count(output.String(), "CaptureInputRequired"), "one warning per recorder")

			for _, failed := range []ToolCall{
				{ToolName: "send_invoice", Response: response, IsError: true, ErrorType: "input_required"},
				{ToolName: "send_invoice", Response: response, Error: errors.New("cannot ask"), ErrorType: "input_required"},
			} {
				client.messages = nil
				require.NoError(t, analytics.CaptureToolCall(context.Background(), failed))
				call := requireCapture(t, client.messages[0])
				assert.Equal(t, "$mcp_tool_call", call.Event)
				assert.Equal(t, true, call.Properties["$mcp_is_error"])
				assert.Equal(t, "input_required", call.Properties["$mcp_error_type"])
				assert.NotContains(t, call.Properties, "$mcp_response")
				for _, private := range []string{"opaque-state", "example.com"} {
					assert.NotContains(t, serialized(t, posthog.Capture{Properties: call.Properties}), private)
				}
			}
			assert.Equal(t, 1, strings.Count(output.String(), "CaptureInputRequired"))
		})
	}
}

func TestCaptureToolCallGivenAnythingElseIsACall(t *testing.T) {
	for name, response := range map[string]any{
		"nothing":               nil,
		"a complete result":     map[string]any{"resultType": "complete", "content": []any{}},
		"the words in a result": map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"resultType":"input_required"}`}}},
		"a task's status":       map[string]any{"task": map[string]any{"status": "input_required"}},
		"a nested result type":  json.RawMessage(`{"structuredContent":{"resultType":"input_required"}}`),
		"a nil MCP SDK result":  (*sdkResult)(nil),
		"a complete SDK result": &sdkResult{},
		"a result that panics":  panickingResult{},
		"text":                  "input_required",
	} {
		t.Run(name, func(t *testing.T) {
			output := captureLog(t)
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "send_invoice", Response: response}))
			require.Len(t, client.messages, 1)
			assert.Empty(t, output.String())
		})
	}
}

// go-sdk v1.9 labels a round only on the way out, and earlier versions send a
// result with only its state as a complete one. Either way the state stays out.
func TestCaptureToolCallNeverSendsTheRequestState(t *testing.T) {
	client := &fakeEnqueueClient{}
	response := &sdkResult{RequestState: "opaque-state"}

	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "send_invoice", Response: response}))

	require.Len(t, client.messages, 1)
	encoded, err := json.Marshal(requireCapture(t, client.messages[0]).Properties)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "opaque-state")
}
