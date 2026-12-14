package posthogmcp_test

import (
	"context"
	"encoding/json"
	"log"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
)

func ExampleAnalytics_CaptureToolCall() {
	client, err := posthog.New("phc_project_key")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	// The request's _meta as the client sent it, decoded from JSON.
	var meta map[string]any
	_ = json.Unmarshal([]byte(`{"io.modelcontextprotocol/clientCapabilities": {"elicitation": {}}}`), &meta)

	analytics := posthogmcp.New(client)
	err = analytics.CaptureToolCall(context.Background(), posthogmcp.ToolCall{
		ToolName:    "search_docs",
		DistinctID:  "user_123",
		Duration:    42 * time.Millisecond,
		RequestMeta: meta, // $mcp_client_capabilities: ["elicitation", "elicitation.form"]
	})
	if err != nil {
		log.Printf("capture MCP analytics: %v", err)
	}
}

// A server that dispatches tools itself captures each round that asks the user
// for input, and the retry that ends the call.
func ExampleAnalytics_CaptureInputRequired() {
	client, err := posthog.New("phc_project_key")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	analytics := posthogmcp.New(client)
	ctx := context.Background()

	// The tool answers with an input_required result.
	err = analytics.CaptureInputRequired(ctx, posthogmcp.InputRequired{
		ToolName: "send_invoice",
		Duration: 3 * time.Millisecond,
		InputRequests: map[string]any{"confirm": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{"mode": "form", "message": "Send the invoice to ada@example.com?"},
		}},
	})
	if err != nil {
		log.Printf("capture MCP analytics: %v", err)
	}

	// The client retries with the request's inputResponses.
	err = analytics.CaptureToolCall(ctx, posthogmcp.ToolCall{
		ToolName:       "send_invoice",
		Duration:       184 * time.Millisecond,
		InputResponses: map[string]any{"confirm": map[string]any{"action": "accept"}},
	})
	if err != nil {
		log.Printf("capture MCP analytics: %v", err)
	}
}
