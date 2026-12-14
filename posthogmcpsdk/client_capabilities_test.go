package posthogmcpsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	capabilitiesKey      = "io.modelcontextprotocol/clientCapabilities"
	capabilitiesProperty = "$mcp_client_capabilities"
)

// connectAt connects a client that speaks protocol. go-sdk before v1.8 speaks
// only the legacy revisions, so the latest one skips there.
func connectAt(t *testing.T, server *mcpsdk.Server, protocol string) *mcpsdk.ClientSession {
	t.Helper()
	if protocol == legacyProtocol && !reflect.ValueOf(mcpsdk.ClientSessionOptions{}).FieldByName("ProtocolVersion").IsValid() {
		return connectInMemory(t, server) // speaks 2025-11-25
	}
	return connectClient(t, server, clientOptions{protocol: protocol})
}

func declaring(capabilities map[string]any) mcpsdk.Meta {
	return mcpsdk.Meta{capabilitiesKey: capabilities}
}

func searchServer(t *testing.T, queue *fakeQueue, opts ...Option) *mcpsdk.Server {
	t.Helper()
	server := newServer()
	Instrument(server, posthogmcp.New(queue), opts...)
	server.AddTool(&mcpsdk.Tool{Name: "search_docs", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "found"}}}, nil
		})
	server.AddTool(&mcpsdk.Tool{Name: "explode", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return nil, errors.New("boom")
		})
	return server
}

func TestInstrumentRecordsClientCapabilities(t *testing.T) {
	for _, protocol := range []string{legacyProtocol, latestProtocol} {
		t.Run(protocol, func(t *testing.T) {
			queue := &fakeQueue{}
			session := connectAt(t, searchServer(t, queue), protocol)

			_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_docs", Meta: declaring(map[string]any{
				"sampling":    map[string]any{"tools": map[string]any{}},
				"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}},
				"extensions":  map[string]any{"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []any{"text/html"}}},
				"roots":       map[string]any{"listChanged": true},
			})})
			require.NoError(t, err)

			assert.Equal(t, []string{
				"elicitation", "elicitation.form", "elicitation.url", "extensions",
				"extensions.io.modelcontextprotocol/ui", "roots", "sampling", "sampling.tools",
			}, queue.onlyToolCall(t)[capabilitiesProperty])
		})
	}
}

// go-sdk v1.8 and later reject a 2026-07-28 request without the key, so a
// request without it is one of a legacy revision.
func TestInstrumentRecordsNoCapabilitiesForARequestWithoutTheKey(t *testing.T) {
	queue := &fakeQueue{}
	session := connectAt(t, searchServer(t, queue), legacyProtocol)

	_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_docs", Meta: declaring(map[string]any{"sampling": map[string]any{}})})
	require.NoError(t, err)
	_, err = session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_docs", Meta: mcpsdk.Meta{"other": "x"}})
	require.NoError(t, err)
	_, err = session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_docs", Meta: mcpsdk.Meta{capabilitiesKey: "sampling"}})
	require.NoError(t, err)

	calls := queue.toolCalls()
	require.Len(t, calls, 3)
	assert.Equal(t, []string{"sampling"}, calls[0].Properties[capabilitiesProperty])
	assert.NotContains(t, calls[1].Properties, capabilitiesProperty, "not carried from the request before")
	assert.NotContains(t, calls[2].Properties, capabilitiesProperty, "not an object")
}

func TestInstrumentRecordsClientCapabilitiesWithParameterCaptureOff(t *testing.T) {
	queue := &fakeQueue{}
	session := connectAt(t, searchServer(t, queue, WithCaptureParameters(false)), legacyProtocol)

	_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_docs", Meta: declaring(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})})
	require.NoError(t, err)

	properties := queue.onlyToolCall(t)
	assert.Equal(t, []string{"elicitation", "elicitation.form"}, properties[capabilitiesProperty])
	assert.NotContains(t, properties, "$mcp_parameters")
}

func TestInstrumentKeepsClientCapabilitiesOffTheException(t *testing.T) {
	queue := &fakeQueue{}
	forged := func(context.Context, *mcpsdk.CallToolRequest, *mcpsdk.CallToolResult, error) (posthog.Properties, error) {
		return posthog.Properties{capabilitiesProperty: []string{"forged"}, "plan": "pro"}, nil
	}
	session := connectAt(t, searchServer(t, queue, WithProperties(forged)), legacyProtocol)

	_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "explode", Meta: declaring(map[string]any{"sampling": map[string]any{}})})
	require.Error(t, err)

	assert.Equal(t, []string{"sampling"}, queue.onlyToolCall(t)[capabilitiesProperty])
	exceptions := queue.exceptions()
	require.Len(t, exceptions, 1)
	assert.NotContains(t, exceptions[0].Properties, capabilitiesProperty)
	assert.Equal(t, "pro", exceptions[0].Properties["plan"])
}

func TestInstrumentRecordsClientCapabilitiesOnEveryEvent(t *testing.T) {
	meta := declaring(map[string]any{"roots": map[string]any{}})
	t.Run("$mcp_unknown_tool", func(t *testing.T) {
		queue := &fakeQueue{}
		session := connectAt(t, searchServer(t, queue), legacyProtocol)
		_, _ = session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "nope", Meta: meta})
		captures := queue.captures("$mcp_unknown_tool")
		require.Len(t, captures, 1)
		assert.Equal(t, []string{"roots"}, captures[0].Properties[capabilitiesProperty])
	})
	t.Run("$mcp_missing_capability", func(t *testing.T) {
		queue := &fakeQueue{}
		session := connectAt(t, searchServer(t, queue, WithMissingCapabilityTool("")), legacyProtocol)
		_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "get_more_tools", Meta: meta,
			Arguments: map[string]any{"context": "I need a tool that exports PDFs"}})
		require.NoError(t, err)
		captures := queue.captures("$mcp_missing_capability")
		require.Len(t, captures, 1)
		assert.Equal(t, []string{"roots"}, captures[0].Properties[capabilitiesProperty])
	})
	t.Run("$mcp_input_required", func(t *testing.T) {
		queue := &fakeQueue{}
		server := newServer()
		Instrument(server, posthogmcp.New(queue))
		addAskingTool(t, server, map[string]any{"confirm": &mcpsdk.ElicitParams{Message: "Deploy?"}})
		session := connectClient(t, server, clientOptions{protocol: latestProtocol, manualRetry: true})

		_, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "deploy", Meta: meta})
		require.NoError(t, err)

		rounds := queue.captures("$mcp_input_required")
		require.Len(t, rounds, 1)
		assert.Equal(t, []string{"roots"}, rounds[0].Properties[capabilitiesProperty])
	})
}

// Concurrent clients of one server each get their own request's declaration.
func TestInstrumentKeepsClientCapabilitiesPerRequestUnderConcurrency(t *testing.T) {
	queue := &fakeQueue{}
	server := searchServer(t, queue)
	const clients = 16
	sessions := make([]*mcpsdk.ClientSession, clients)
	for i := range sessions {
		sessions[i] = connectAt(t, server, legacyProtocol)
	}
	var wg sync.WaitGroup
	for i, session := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 4 {
				params := &mcpsdk.CallToolParams{Name: "search_docs", Arguments: map[string]any{"call": fmt.Sprintf("%d_%d", i, j)}}
				if (i+j)%2 == 0 {
					params.Meta = declaring(map[string]any{fmt.Sprintf("c%d_%d", i, j): map[string]any{}})
				}
				_, err := session.CallTool(context.Background(), params)
				assert.NoError(t, err)
			}
		}()
	}
	wg.Wait()

	calls := queue.toolCalls()
	require.Len(t, calls, clients*4)
	for _, call := range calls {
		request := call.Properties["$mcp_parameters"].(map[string]any)["request"].(map[string]any)
		arguments := request["params"].(map[string]any)["arguments"].(map[string]any)
		var i, j int
		_, err := fmt.Sscanf(arguments["call"].(string), "%d_%d", &i, &j)
		require.NoError(t, err)
		if (i+j)%2 == 0 {
			assert.Equal(t, []string{fmt.Sprintf("c%d_%d", i, j)}, call.Properties[capabilitiesProperty])
		} else {
			assert.NotContains(t, call.Properties, capabilitiesProperty)
		}
	}
}

// A 2026-07-28 request over stateless streamable HTTP, as a client sends it.
func TestInstrumentRecordsClientCapabilitiesOverStatelessHTTP(t *testing.T) {
	queue := &fakeQueue{}
	server := searchServer(t, queue)
	httpServer := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(
		func(*http.Request) *mcpsdk.Server { return server }, &mcpsdk.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(httpServer.Close)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_docs","arguments":{},"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"raw-client","version":"1.0.0"},` +
		`"io.modelcontextprotocol/clientCapabilities":{"elicitation":{},"roots":{"listChanged":true},"x":[{}]}}}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", latestProtocol)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "search_docs")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(answer), "nsupported protocol version") {
		t.Skip("this go-sdk does not speak 2026-07-28")
	}
	require.Equal(t, http.StatusOK, resp.StatusCode, string(answer))

	properties := queue.onlyToolCall(t)
	assert.Equal(t, []string{"elicitation", "elicitation.form", "roots"}, properties[capabilitiesProperty])
	assert.Equal(t, "raw-client", properties["$mcp_client_name"])
	wire, err := json.Marshal(queue.toolCalls()[0].APIfy())
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"$mcp_client_capabilities":["elicitation","elicitation.form","roots"]`)
}
