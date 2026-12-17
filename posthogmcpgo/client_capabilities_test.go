package posthogmcpgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	capabilitiesKey      = "io.modelcontextprotocol/clientCapabilities"
	capabilitiesProperty = "$mcp_client_capabilities"
)

func capabilitiesServer(queue *fakeQueue, opts ...Option) *server.MCPServer {
	s := server.NewMCPServer("search-server", "1.0.0", server.WithToolCapabilities(true), Instrument(posthogmcp.New(queue), opts...))
	s.AddTool(mcp.NewTool("search_docs", mcp.WithString("query")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("found"), nil
	})
	s.AddTool(mcp.NewTool("explode"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("boom")
	})
	return s
}

// postCall sends one tools/call over stateless streamable HTTP with meta as
// its raw _meta, and returns the HTTP status.
func postCall(t *testing.T, url, meta, query string) int {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_docs","arguments":{"query":"` + query + `"}`
	if meta != "" {
		body += `,"_meta":` + meta
	}
	body += `}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if strings.Contains(meta, latestProtocol) {
		req.Header.Set("Mcp-Protocol-Version", latestProtocol)
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "search_docs")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode
}

func latestMeta(capabilities string) string {
	meta := `{"io.modelcontextprotocol/protocolVersion":"` + latestProtocol + `","io.modelcontextprotocol/clientInfo":{"name":"raw","version":"1"}`
	if capabilities != "" {
		meta += `,"` + capabilitiesKey + `":` + capabilities
	}
	return meta + `}`
}

// Raw JSON-RPC over stateless streamable HTTP. mcp-go v1.7 and later speak
// 2026-07-28 and reject such a request without the key; the floor, v0.58,
// speaks only legacy revisions but serves any stateless request, so the
// property follows the key whatever the revision.
func TestInstrumentRecordsClientCapabilitiesOverStatelessHTTP(t *testing.T) {
	for _, test := range []struct {
		name string
		meta string
		want any
	}{
		{
			name: "2026-07-28 with the key",
			meta: latestMeta(`{"sampling":{"tools":{}},"elicitation":{"form":{},"url":{}},"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html"]}},"roots":{"listChanged":true}}`),
			want: []string{"elicitation", "elicitation.form", "elicitation.url", "extensions", "extensions.io.modelcontextprotocol/ui", "roots", "sampling", "sampling.tools"},
		},
		{name: "2026-07-28 declaring nothing", meta: latestMeta(`{}`), want: []string{}},
		{name: "an older revision with the key", meta: `{"` + capabilitiesKey + `":{"elicitation":{}}}`, want: []string{"elicitation", "elicitation.form"}},
		{name: "an older revision without the key", meta: `{"progressToken":"p"}`},
		{name: "an older revision without _meta"},
		{name: "an older revision with a key that is not an object", meta: `{"` + capabilitiesKey + `":["sampling"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			url := newStreamableHTTPServer(t, capabilitiesServer(queue), server.WithStateLess(true)).URL + "/mcp"

			status := postCall(t, url, test.meta, "q")
			if status != http.StatusOK && strings.Contains(test.meta, latestProtocol) {
				t.Skipf("this mcp-go does not serve 2026-07-28 here (HTTP %d)", status)
			}
			require.Equal(t, http.StatusOK, status)

			properties := queue.onlyToolCall(t)
			if test.want == nil {
				assert.NotContains(t, properties, capabilitiesProperty)
				return
			}
			assert.Equal(t, test.want, properties[capabilitiesProperty])
		})
	}
}

// connectLegacy connects an in-process client of a legacy revision, which sends
// _meta as the caller wrote it. A 2026-07-28 client of mcp-go v1.7 and later
// replaces the declaration with its own.
func connectLegacy(t *testing.T, s *server.MCPServer) *client.Client {
	t.Helper()
	c, err := client.NewInProcessClient(s)
	require.NoError(t, err)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Close() })
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = legacyProtocol
	init.Params.ClientInfo = mcp.Implementation{Name: "test-client", Version: "2.0.0"}
	_, err = c.Initialize(t.Context(), init)
	require.NoError(t, err)
	return c
}

func callWithCapabilities(t *testing.T, c interface {
	CallTool(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
}, name string, capabilities map[string]any) error {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	if capabilities != nil {
		req.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{capabilitiesKey: capabilities}}
	}
	_, err := c.CallTool(t.Context(), req)
	return err
}

func TestInstrumentKeepsClientCapabilitiesOffTheException(t *testing.T) {
	queue := &fakeQueue{}
	forged := func(context.Context, mcp.CallToolRequest, *mcp.CallToolResult, error) (posthog.Properties, error) {
		return posthog.Properties{capabilitiesProperty: []string{"forged"}, "plan": "pro"}, nil
	}
	c := connectLegacy(t, capabilitiesServer(queue, WithProperties(forged)))

	require.Error(t, callWithCapabilities(t, c, "explode", map[string]any{"sampling": map[string]any{}}))

	assert.Equal(t, []string{"sampling"}, queue.onlyToolCall(t)[capabilitiesProperty])
	exceptions := queue.exceptions()
	require.Len(t, exceptions, 1)
	assert.NotContains(t, exceptions[0].Properties, capabilitiesProperty)
	assert.Equal(t, "pro", exceptions[0].Properties["plan"])
}

func TestInstrumentRecordsClientCapabilitiesWithParameterCaptureOff(t *testing.T) {
	queue := &fakeQueue{}
	c := connectLegacy(t, capabilitiesServer(queue, WithCaptureParameters(false)))

	require.NoError(t, callWithCapabilities(t, c, "search_docs", map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}))

	properties := queue.onlyToolCall(t)
	assert.Equal(t, []string{"elicitation", "elicitation.form"}, properties[capabilitiesProperty])
	assert.NotContains(t, properties, "$mcp_parameters")
}

// Requests of one session in turn, and of many clients at once, never share
// their declarations.
func TestInstrumentKeepsClientCapabilitiesPerRequest(t *testing.T) {
	t.Run("in turn", func(t *testing.T) {
		queue := &fakeQueue{}
		c := connectLegacy(t, capabilitiesServer(queue))
		require.NoError(t, callWithCapabilities(t, c, "search_docs", map[string]any{"sampling": map[string]any{}}))
		require.NoError(t, callWithCapabilities(t, c, "search_docs", nil))

		calls := queue.toolCalls()
		require.Len(t, calls, 2)
		assert.Equal(t, []string{"sampling"}, calls[0].Properties[capabilitiesProperty])
		assert.NotContains(t, calls[1].Properties, capabilitiesProperty)
	})
	t.Run("concurrently", func(t *testing.T) {
		queue := &fakeQueue{}
		url := newStreamableHTTPServer(t, capabilitiesServer(queue), server.WithStateLess(true)).URL + "/mcp"
		const calls = 64
		var wg sync.WaitGroup
		for i := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				meta := ""
				if i%2 == 0 {
					meta = `{"` + capabilitiesKey + `":{"c` + fmt.Sprint(i) + `":{}}}`
				}
				assert.Equal(t, http.StatusOK, postCall(t, url, meta, fmt.Sprint(i)))
			}()
		}
		wg.Wait()

		captured := queue.toolCalls()
		require.Len(t, captured, calls)
		for _, call := range captured {
			var parameters struct {
				Request struct {
					Params struct {
						Arguments struct{ Query string } `json:"arguments"`
					} `json:"params"`
				} `json:"request"`
			}
			require.NoError(t, json.Unmarshal([]byte(jsonString(t, call.Properties["$mcp_parameters"])), &parameters))
			var i int
			_, err := fmt.Sscan(parameters.Request.Params.Arguments.Query, &i)
			require.NoError(t, err)
			if i%2 == 0 {
				assert.Equal(t, []string{fmt.Sprintf("c%d", i)}, call.Properties[capabilitiesProperty])
			} else {
				assert.NotContains(t, call.Properties, capabilitiesProperty)
			}
		}
	})
}

// The round and the retry carry their own request's declaration; each
// rpcClient call declares a bare elicitation. It skips on the pinned mcp-go,
// which has no multi round-trip results; CI runs it on mcp-go v1.7.0.
func TestInputRequiredRecordsClientCapabilities(t *testing.T) {
	queue := &fakeQueue{}
	c := newRPCClient(t, newRoundServer(queue, askingHandler(t, "confirm"), false))

	c.call(nil)
	c.call(accept("confirm"))

	rounds := queue.captures("$mcp_input_required")
	require.Len(t, rounds, 1)
	assert.Equal(t, []string{"elicitation", "elicitation.form"}, rounds[0].Properties[capabilitiesProperty])
	assert.Equal(t, []string{"elicitation", "elicitation.form"}, queue.onlyToolCall(t)[capabilitiesProperty])
}
