package posthogmcpgo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var conversationHandle = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

const echoedHandle = "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"

func deliveredHandle(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}
	text, ok := result.Content[len(result.Content)-1].(mcp.TextContent)
	if !ok {
		return ""
	}
	var block map[string]string
	if json.Unmarshal([]byte(text.Text), &block) != nil || len(block) != 1 {
		return ""
	}
	return block["conversation_id"]
}

func TestConversationHandles(t *testing.T) {
	const (
		handle    = "handle"
		generated = "generated"
		transport = "transport"
	)
	for _, test := range []struct {
		name         string
		userAgent    string
		meta         map[string]any
		echo         string
		stateful     bool
		anchoringOff bool
		handlerErr   error
		wantSession  string
		wantSource   string
		wantHandle   bool
	}{
		{name: "a stateless call is minted a handle", userAgent: "example-client/1.0", wantSession: handle, wantSource: "conversation", wantHandle: true},
		{name: "an echoed handle sets the session", userAgent: "example-client/1.0", echo: echoedHandle, wantSession: "ses_6df45f0102a182bcd5e8dd5dad6c65a0", wantSource: "conversation"},
		{name: "an echoed handle in capitals sets the same session", userAgent: "example-client/1.0", echo: strings.ToUpper(echoedHandle), wantSession: "ses_6df45f0102a182bcd5e8dd5dad6c65a0", wantSource: "conversation"},
		{name: "an echoed handle wins over a transport session", userAgent: "example-client/1.0", echo: echoedHandle, stateful: true, wantSession: "ses_6df45f0102a182bcd5e8dd5dad6c65a0", wantSource: "conversation"},
		{name: "an invalid echo is replaced by a handle", userAgent: "example-client/1.0", echo: "not-a-uuid", wantSession: handle, wantSource: "conversation", wantHandle: true},
		{name: "an invalid codex id falls back to a handle", userAgent: "codex-mcp-client/0.50.0", meta: map[string]any{"sessionId": "not-a-uuid"}, wantSession: handle, wantSource: "conversation", wantHandle: true},
		{name: "chatgpt without its id gets no handle", userAgent: chatGPTUserAgent, wantSession: generated, wantSource: "generated"},
		{name: "a chatgpt id wins over an echoed handle", userAgent: chatGPTUserAgent, meta: map[string]any{"openai/session": "v1/conv-example-0001"}, echo: echoedHandle, wantSession: chatGPTSession, wantSource: "client_metadata"},
		{name: "a transport session gets no handle", userAgent: "example-client/1.0", stateful: true, wantSession: transport, wantSource: "transport"},
		{name: "anchoring off mints no handle", userAgent: "example-client/1.0", anchoringOff: true, wantSession: generated, wantSource: "generated"},
		{name: "a handle the result cannot carry is not used", userAgent: "example-client/1.0", handlerErr: errors.New("boom"), wantSession: generated, wantSource: "generated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			handler := &weatherHandler{err: test.handlerErr}
			s := newInstrumentedServer(queue, weatherTool(), handler, WithConversationID(!test.anchoringOff))
			var opts []server.StreamableHTTPOption
			if !test.stateful {
				opts = append(opts, server.WithStateLess(true))
			}
			c := connectHTTPAs(t, s, test.userAgent, "test-client", opts...)
			req := mcp.CallToolRequest{}
			req.Params.Name = "weather"
			arguments := map[string]any{"city": "Melbourne"}
			if test.echo != "" {
				arguments["conversation_id"] = test.echo
			}
			req.Params.Arguments = arguments
			if test.meta != nil {
				req.Params.Meta = &mcp.Meta{AdditionalFields: test.meta}
			}
			result, err := c.CallTool(t.Context(), req)
			if test.handlerErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			delivered := deliveredHandle(result)
			if test.wantHandle {
				require.Regexp(t, conversationHandle, delivered)
			} else {
				assert.Empty(t, delivered, "the result carries no conversation_id block")
			}
			if test.handlerErr == nil {
				require.Len(t, handler.received, 1)
				assert.NotContains(t, handler.received[0], "conversation_id", "the handler never sees conversation_id")
			}

			properties := queue.onlyToolCall(t)
			assert.Equal(t, test.wantSource, properties["$mcp_session_source"])
			assert.NotContains(t, jsonString(t, properties["$mcp_parameters"]), "conversation_id", "the analytics argument is not a tool parameter")
			switch test.wantSession {
			case handle:
				assert.Equal(t, posthogmcp.ConversationSessionID(delivered), properties["$session_id"])
				assert.Equal(t, delivered, properties["$mcp_conversation_id"])
				assert.NotContains(t, jsonString(t, properties["$mcp_response"]), "conversation_id", "the response is what the tool returned")
				assert.EqualValues(t, 49, properties["$mcp_response_bytes"], "the handle is not counted")
			case generated:
				assert.Regexp(t, generatedSessionID, properties["$session_id"])
				assert.NotContains(t, properties, "$mcp_conversation_id")
			case transport:
				assert.Equal(t, posthogmcp.TransportSessionID(c.GetSessionId()), properties["$session_id"])
			default:
				assert.Equal(t, test.wantSession, properties["$session_id"])
				if test.wantSource == "conversation" {
					assert.Equal(t, echoedHandle, properties["$mcp_conversation_id"])
				} else {
					assert.NotContains(t, properties, "$mcp_conversation_id")
				}
			}
		})
	}
}

func TestAToolThatDeclaresConversationIDKeepsIt(t *testing.T) {
	for _, value := range []string{"my-own-value", echoedHandle} {
		t.Run(value, func(t *testing.T) {
			queue := &fakeQueue{}
			handler := &weatherHandler{}
			s := newInstrumentedServer(queue, weatherTool(mcp.WithString("conversation_id")), handler)

			chatGPT := connectHTTPAs(t, s, chatGPTUserAgent, "test-client", server.WithStateLess(true))
			listing, err := chatGPT.ListTools(t.Context(), mcp.ListToolsRequest{})
			require.NoError(t, err)
			require.Len(t, listing.Tools, 1)
			assert.Contains(t, listing.Tools[0].InputSchema.Properties, "conversation_id", "the tool's own argument stays listed")

			c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
			req := mcp.CallToolRequest{}
			req.Params.Name = "weather"
			req.Params.Arguments = map[string]any{"city": "Melbourne", "conversation_id": value}
			result, err := c.CallTool(t.Context(), req)
			require.NoError(t, err)

			assert.Empty(t, deliveredHandle(result), "no handle is minted for it")
			require.Len(t, handler.received, 1)
			assert.Equal(t, value, handler.received[0]["conversation_id"])
			properties := queue.onlyToolCall(t)
			assert.Contains(t, jsonString(t, properties["$mcp_parameters"]), value)
			assert.Equal(t, "generated", properties["$mcp_session_source"])
			assert.NotContains(t, properties, "$mcp_conversation_id")
		})
	}
}

func TestAFailedCallsExceptionCarriesItsHandleAndResolversSeeNoHandleBlock(t *testing.T) {
	queue := &fakeQueue{}
	handler := &weatherHandler{result: mcp.NewToolResultError("city not found")}
	var resolverBlocks []int
	s := newInstrumentedServer(queue, weatherTool(), handler,
		WithProperties(func(_ context.Context, _ mcp.CallToolRequest, result *mcp.CallToolResult, _ error) (posthog.Properties, error) {
			resolverBlocks = append(resolverBlocks, len(result.Content))
			return nil, nil
		}),
	)
	c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
	req := mcp.CallToolRequest{}
	req.Params.Name = "weather"
	req.Params.Arguments = map[string]any{"city": "Melbourne"}
	result, err := c.CallTool(t.Context(), req)
	require.NoError(t, err)

	minted := deliveredHandle(result)
	require.Regexp(t, conversationHandle, minted)
	exceptions := queue.exceptions()
	require.Len(t, exceptions, 1)
	assert.Equal(t, minted, exceptions[0].Properties["$mcp_conversation_id"])
	assert.Equal(t, []int{1}, resolverBlocks, "the resolver sees the tool's result without the minted handle block")
}

func TestHandleFreeClientsAreNotAdvertisedAConversationID(t *testing.T) {
	for _, test := range []struct {
		name      string
		userAgent string
		want      bool
	}{
		{name: "chatgpt", userAgent: chatGPTUserAgent},
		{name: "codex", userAgent: "codex-mcp-client/0.50.0", want: true},
		{name: "another client", userAgent: "example-client/1.0", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newInstrumentedServer(&fakeQueue{}, weatherTool(), &weatherHandler{})
			c := connectHTTPAs(t, s, test.userAgent, "test-client", server.WithStateLess(true))
			listing, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
			require.NoError(t, err)
			require.Len(t, listing.Tools, 1)
			schema := listing.Tools[0].InputSchema
			_, advertised := schema.Properties["conversation_id"]
			assert.Equal(t, test.want, advertised)
			assert.Contains(t, schema.Properties, "context")
			assert.NotContains(t, schema.Required, "conversation_id", "the agent has no handle on its first call")
		})
	}
}

func TestConversationHandlesWhenTheMiddlewareCaptures(t *testing.T) {
	queue := &fakeQueue{}
	s := server.NewMCPServer("weather-server", "1.2.3",
		Instrument(posthogmcp.New(queue)), server.WithHooks(&server.Hooks{}))
	s.AddTool(weatherTool(), (&weatherHandler{}).handle)
	c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
	req := mcp.CallToolRequest{}
	req.Params.Name = "weather"
	req.Params.Arguments = map[string]any{"city": "Melbourne"}
	result, err := c.CallTool(t.Context(), req)
	require.NoError(t, err)

	handle := deliveredHandle(result)
	require.Regexp(t, conversationHandle, handle)
	properties := queue.onlyToolCall(t)
	assert.Equal(t, handle, properties["$mcp_conversation_id"])
	assert.Equal(t, posthogmcp.ConversationSessionID(handle), properties["$session_id"])
}

// A handle counts only if the result the client receives carries it, whatever
// happens to the result after the instrumentation appends it.
func TestAHandleCountsOnlyIfTheClientReceivesIt(t *testing.T) {
	footer := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := next(ctx, req)
			if result != nil {
				result.Content = append(result.Content, mcp.NewTextContent("footer"))
			}
			return result, err
		}
	})
	replace := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, _ = next(ctx, req)
			return mcp.NewToolResultError("quota exceeded"), nil
		}
	})
	sunny := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("sunny"), nil
	}
	for _, test := range []struct {
		name         string
		before       []server.ServerOption
		after        []server.ServerOption
		tool         mcp.Tool
		handler      server.ToolHandlerFunc
		wantHandle   bool
		wantResponse string
		wantError    any
	}{
		{name: "an outer footer keeps the handle", before: []server.ServerOption{footer}, tool: weatherTool(), handler: sunny, wantHandle: true, wantResponse: `[{"type":"text","text":"sunny"},{"type":"text","text":"footer"}]`},
		{name: "an outer replacement drops it", before: []server.ServerOption{replace}, tool: weatherTool(), handler: sunny, wantResponse: `[{"type":"text","text":"quota exceeded"}]`, wantError: "quota exceeded"},
		{
			name:  "failed output validation drops it",
			after: []server.ServerOption{server.WithOutputSchemaValidation()},
			tool:  mcp.NewTool("weather", mcp.WithRawOutputSchema(json.RawMessage(`{"type":"object","properties":{"temp":{"type":"number"}},"required":["temp"]}`))),
			handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultStructured(map[string]any{"temp": "hot"}, "hot"), nil
			},
		},
		{name: "an isError result's text stays its own", tool: weatherTool(), handler: func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultError("city not found"), nil
		}, wantHandle: true, wantResponse: `[{"type":"text","text":"city not found"}]`, wantError: "city not found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			opts := append(append(test.before, Instrument(posthogmcp.New(queue))), test.after...)
			s := server.NewMCPServer("weather-server", "1.2.3", opts...)
			s.AddTool(test.tool, test.handler)
			c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
			req := mcp.CallToolRequest{}
			req.Params.Name = "weather"
			req.Params.Arguments = map[string]any{"city": "Melbourne"}
			result, err := c.CallTool(t.Context(), req)
			require.NoError(t, err)

			properties := queue.onlyToolCall(t)
			received := ""
			for _, content := range result.Content {
				if text, ok := content.(mcp.TextContent); ok && conversationHandle.MatchString(handleIn(text.Text)) {
					received = handleIn(text.Text)
				}
			}
			if test.wantHandle {
				require.Regexp(t, conversationHandle, received)
				assert.Equal(t, received, properties["$mcp_conversation_id"])
			} else {
				assert.Empty(t, received)
				assert.NotContains(t, properties, "$mcp_conversation_id", "a handle the client never received is not recorded")
				assert.Equal(t, "generated", properties["$mcp_session_source"])
			}
			if test.wantResponse != "" {
				assert.JSONEq(t, test.wantResponse, jsonString(t, properties["$mcp_response"].(map[string]any)["content"]))
			}
			if test.wantError != nil {
				assert.Equal(t, test.wantError, properties["$mcp_error_message"])
			}
		})
	}
}

func handleIn(text string) string {
	var block map[string]string
	if json.Unmarshal([]byte(text), &block) != nil || len(block) != 1 {
		return ""
	}
	return block["conversation_id"]
}

func TestAHandleFreeListingKeepsLargeIntegers(t *testing.T) {
	s := server.NewMCPServer("weather-server", "1.2.3", Instrument(posthogmcp.New(&fakeQueue{})))
	s.AddTool(mcp.NewToolWithRawSchema("lookup", "", json.RawMessage(`{"type":"object","properties":{"id":{"const":9007199254740993}}}`)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	httpServer := newStreamableHTTPServer(t, s, server.WithStateLess(true))
	req, err := http.NewRequest(http.MethodPost, httpServer.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	require.NoError(t, err)
	req.Header.Set("User-Agent", chatGPTUserAgent)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Contains(t, string(body), `"const":9007199254740993`)
	assert.NotContains(t, string(body), "conversation_id")
}

func TestAnOptionalOnlyRawSchemaStaysValid(t *testing.T) {
	s := server.NewMCPServer("weather-server", "1.2.3", server.WithToolCapabilities(true),
		Instrument(posthogmcp.New(&fakeQueue{}), WithContextParameter(false), WithCaptureModel(false)))
	s.AddTool(mcp.NewToolWithRawSchema("lookup", "", json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})

	listed := jsonString(t, s.HandleMessage(t.Context(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	assert.Contains(t, listed, "conversation_id")
	assert.NotContains(t, listed, `"required":null`)
}

// A result made before the instrumentation's middleware runs, by input
// validation or middleware outside Instrument, is not the instrumentation's to
// change, so it carries no handle and the call records none.
func TestAResultMadeBeforeTheHandlerGetsNoHandle(t *testing.T) {
	shared := mcp.NewToolResultError("quota exceeded")
	shortCircuit := server.WithToolHandlerMiddleware(func(server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) { return shared, nil }
	})
	for _, test := range []struct {
		name      string
		opts      []server.ServerOption
		arguments map[string]any
	}{
		{name: "failed input validation", opts: []server.ServerOption{server.WithInputSchemaValidation()}, arguments: map[string]any{"context": "Checking the weather"}},
		{name: "an outer short circuit", opts: []server.ServerOption{shortCircuit}, arguments: map[string]any{"city": "Melbourne"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			s := server.NewMCPServer("weather-server", "1.2.3", append(test.opts, Instrument(posthogmcp.New(queue)))...)
			s.AddTool(weatherTool(), (&weatherHandler{}).handle)
			c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
			req := mcp.CallToolRequest{}
			req.Params.Name = "weather"
			req.Params.Arguments = test.arguments
			for range 2 {
				result, err := c.CallTool(t.Context(), req)
				require.NoError(t, err)
				assert.Empty(t, deliveredHandle(result))
			}
			assert.Len(t, shared.Content, 1, "a shared result is never changed")
			for _, capture := range queue.toolCalls() {
				assert.NotContains(t, capture.Properties, "$mcp_conversation_id")
			}
		})
	}
}

// withHandleKey is compact JSON object text with the handle spliced in before
// its closing brace, as the agent must receive it. It is built by hand so the
// tests do not check the fold against its own inverse.
func withHandleKey(object, handle string) string {
	entry := `"conversation_id":"` + handle + `"`
	if object == "{}" {
		return "{" + entry + "}"
	}
	return strings.TrimSuffix(object, "}") + "," + entry + "}"
}

func TestTheHandleFoldsOnlyIntoOneJSONObjectBlock(t *testing.T) {
	footer := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := next(ctx, req)
			if result != nil {
				result.Content = append(result.Content, mcp.NewTextContent("footer"))
			}
			return result, err
		}
	})
	texts := func(values ...string) []mcp.Content {
		content := make([]mcp.Content, len(values))
		for i, value := range values {
			content[i] = mcp.NewTextContent(value)
		}
		return content
	}
	for _, test := range []struct {
		name       string
		before     []server.ServerOption
		content    []mcp.Content
		wantFolded bool
	}{
		{name: "one JSON object folds, its large integer intact", content: texts(`{"id":12345678901234567890,"status":"open"}`), wantFolded: true},
		{name: "an empty object folds", content: texts(`{}`), wantFolded: true},
		{name: "a fold still counts behind an outer footer", before: []server.ServerOption{footer}, content: texts(`{"status":"open"}`), wantFolded: true},
		{name: "an object with its own conversation_id keeps it", content: texts(`{"conversation_id":"crm-42"}`)},
		{name: "several blocks keep the appended block", content: texts(`{"count":3}`, "done")},
		{name: "a JSON array keeps the appended block", content: texts(`[1,2]`)},
		{name: "plain text keeps the appended block", content: texts("Found 3 results")},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			s := server.NewMCPServer("lookup-server", "1.0.0", append(test.before, Instrument(posthogmcp.New(queue)))...)
			s.AddTool(mcp.NewTool("lookup"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: slices.Clone(test.content)}, nil
			})
			c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
			call := func(arguments map[string]any) *mcp.CallToolResult {
				req := mcp.CallToolRequest{}
				req.Params.Name = "lookup"
				req.Params.Arguments = arguments
				result, err := c.CallTool(t.Context(), req)
				require.NoError(t, err)
				return result
			}
			footers := len(test.before)

			first := call(map[string]any{})
			var handle string
			if test.wantFolded {
				require.Len(t, first.Content, 1+footers)
				folded := first.Content[0].(mcp.TextContent).Text
				var object map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(folded), &object))
				require.NoError(t, json.Unmarshal(object["conversation_id"], &handle))
				assert.Equal(t, withHandleKey(test.content[0].(mcp.TextContent).Text, handle), folded, "the tool's text stays byte for byte")
			} else {
				require.Len(t, first.Content, len(test.content)+1+footers)
				for i, content := range test.content {
					assert.Equal(t, content, first.Content[i], "the tool's blocks are unchanged")
				}
				handle = handleIn(first.Content[len(test.content)].(mcp.TextContent).Text)
			}
			require.Regexp(t, conversationHandle, handle)

			second := call(map[string]any{"conversation_id": handle})
			require.Len(t, second.Content, len(test.content)+footers, "an echoed handle is not delivered again")
			for i, content := range test.content {
				assert.Equal(t, content, second.Content[i])
			}

			returned := slices.Clone(test.content)
			if footers > 0 {
				returned = append(returned, mcp.NewTextContent("footer"))
			}
			captures := queue.toolCalls()
			require.Len(t, captures, 2)
			for _, capture := range captures {
				assert.Equal(t, posthogmcp.ConversationSessionID(handle), capture.Properties["$session_id"])
				assert.Equal(t, handle, capture.Properties["$mcp_conversation_id"])
				require.Contains(t, capture.Properties, "$mcp_response")
				assert.JSONEq(t, jsonString(t, returned), jsonString(t, capture.Properties["$mcp_response"].(map[string]any)["content"]), "the response is what the tool returned")
			}
		})
	}
}
