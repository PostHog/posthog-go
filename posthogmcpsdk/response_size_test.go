package posthogmcpsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/posthog/posthog-go/v2/posthogmcp"
)

func TestInstrumentRecordsTheSizeOfTheToolsOwnResult(t *testing.T) {
	text := func(text string) *mcpsdk.CallToolResult {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: text}}}
	}
	structured := text(`{"count":3,"note":null}`)
	structured.StructuredContent = json.RawMessage(`{"count":3,"note":null}`)
	failed := text("record not found")
	failed.IsError = true
	for _, test := range []struct {
		name        string
		result      *mcpsdk.CallToolResult
		err         error
		want        any
		wantRounded any
	}{
		{name: "text", result: text("Found 3 results"), want: 54, wantRounded: 1024},
		{name: "text the SDK escapes", result: text("<b>&</b>"), want: 47, wantRounded: 1024},
		{name: "structured", result: structured, want: 110, wantRounded: 1024},
		{name: "error result", result: failed, want: 55, wantRounded: 1024},
		{name: "media", result: &mcpsdk.CallToolResult{Content: []mcpsdk.Content{
			&mcpsdk.ImageContent{Data: make([]byte, 15_000), MIMEType: "image/png"},
		}}, want: 20_063, wantRounded: 20_480},
		{name: "no content", result: &mcpsdk.CallToolResult{}, want: 14, wantRounded: 1024},
		{name: "large", result: text(strings.Repeat("a", 2_000_000)), want: 2_000_039, wantRounded: 2_000_896},
		{name: "raised error", err: errors.New("upstream timed out")},
		{name: "raised error with a result go-sdk drops", result: text("partial"), err: errors.New("upstream timed out")},
	} {
		for _, captureResponses := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, capture %t", test.name, captureResponses), func(t *testing.T) {
				queue := &fakeQueue{}
				server := newServer()
				Instrument(server, posthogmcp.New(queue), WithCaptureResponses(captureResponses))
				server.AddTool(
					&mcpsdk.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
						return test.result, test.err
					},
				)

				_, err := connectInMemory(t, server).CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "lookup"})
				require.Equal(t, test.err != nil, err != nil, "%v", err)

				properties := queue.onlyToolCall(t)
				want := test.want
				if !captureResponses {
					want = test.wantRounded
					assert.NotContains(t, properties, "$mcp_response")
				}
				if want == nil {
					assert.NotContains(t, properties, "$mcp_response_bytes")
				} else {
					assert.EqualValues(t, want, properties["$mcp_response_bytes"])
				}
			})
		}
	}
}

func TestTheDeliveredHandleIsNotCounted(t *testing.T) {
	queue := &fakeQueue{}
	server := newSessionlessServer()
	Instrument(server, posthogmcp.New(queue))
	server.AddTool(
		&mcpsdk.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "Found 3 results"}}}, nil
		},
	)

	body := postStatelessToolCall(t, server, nil, `{"name":"lookup","arguments":{}}`)

	assert.Contains(t, body, "conversation_id")
	assert.EqualValues(t, 54, queue.onlyToolCall(t)["$mcp_response_bytes"])
}
