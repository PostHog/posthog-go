package posthogmcpsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var conversationHandle = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// The cross-SDK vector from the MCP analytics spec.
const (
	vectorHandle    = "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"
	vectorSessionID = "ses_6df45f0102a182bcd5e8dd5dad6c65a0"
)

type transport int

const (
	statelessHTTP transport = iota
	statefulHTTP
	inMemory
)

func connect(t *testing.T, server *mcpsdk.Server, over transport) *mcpsdk.ClientSession {
	t.Helper()
	if over == inMemory {
		return connectInMemory(t, server)
	}
	handler := mcpsdk.NewStreamableHTTPHandler(
		func(*http.Request) *mcpsdk.Server { return server },
		&mcpsdk.StreamableHTTPOptions{Stateless: over == statelessHTTP},
	)
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "http-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &mcpsdk.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// newSessionlessServer issues no Mcp-Session-Id, so over stateless HTTP no
// request carries a transport session.
func newSessionlessServer() *mcpsdk.Server {
	return mcpsdk.NewServer(
		&mcpsdk.Implementation{Name: "test-server", Version: "1.0.0"},
		&mcpsdk.ServerOptions{GetSessionID: func() string { return "" }},
	)
}

// deliveredHandle is the handle the result delivers: in its trailing
// conversation_id text block, or folded into the JSON object of a result that
// is one text block. It is "" when the result carries neither.
func deliveredHandle(t *testing.T, result *mcpsdk.CallToolResult) string {
	t.Helper()
	if len(result.Content) == 0 {
		return ""
	}
	text, ok := result.Content[len(result.Content)-1].(*mcpsdk.TextContent)
	if !ok {
		return ""
	}
	var block map[string]json.RawMessage
	if json.Unmarshal([]byte(text.Text), &block) != nil {
		return ""
	}
	if len(block) != 1 && len(result.Content) != 1 {
		return ""
	}
	var handle string
	if json.Unmarshal(block["conversation_id"], &handle) != nil {
		return ""
	}
	return handle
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

func TestStatelessHTTPConversationHandleSharesASession(t *testing.T) {
	queue := &fakeQueue{}
	server := newSessionlessServer()
	Instrument(server, posthogmcp.New(queue))
	addWeatherTool(server, nil)
	session := connect(t, server, statelessHTTP)
	_, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)

	first, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{
		Name:      "weather",
		Arguments: map[string]any{"city": "Melbourne"},
	})
	require.NoError(t, err)
	handle := deliveredHandle(t, first)
	require.Regexp(t, conversationHandle, handle)
	require.Len(t, first.Content, 1, "the handle rides inside the tool's JSON text")
	assert.Equal(t, withHandleKey(`{"temperature":21}`, handle), first.Content[0].(*mcpsdk.TextContent).Text)
	assert.JSONEq(t, `{"temperature":21,"_mcp_instructions":{"conversation_id":"`+handle+`"}}`, jsonString(t, first.StructuredContent))

	second, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{
		Name:      "weather",
		Arguments: map[string]any{"city": "Melbourne", "conversation_id": handle},
	})
	require.NoError(t, err)
	require.False(t, second.IsError, "the typed tool received the injected conversation_id")
	assert.Len(t, second.Content, 1, "an echoed handle is not delivered again")
	assert.JSONEq(t, `{"temperature":21,"_mcp_instructions":{"conversation_id":"`+handle+`"}}`, jsonString(t, second.StructuredContent))

	captures := queue.toolCalls()
	require.Len(t, captures, 2)
	for _, capture := range captures {
		assert.Equal(t, deterministicSessionID(handle), capture.Properties["$session_id"])
		assert.Equal(t, handle, capture.Properties["$mcp_conversation_id"])
		assert.JSONEq(t, `{"city":"Melbourne"}`, jsonString(t, capture.Properties["$mcp_parameters"].(map[string]any)["request"].(map[string]any)["params"].(map[string]any)["arguments"]))
	}
}

// sessionIDDroppingTransport is an HTTP client that never sends the
// Mcp-Session-Id it was issued.
type sessionIDDroppingTransport struct{}

func (sessionIDDroppingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Del("Mcp-Session-Id")
	return http.DefaultTransport.RoundTrip(req)
}

// A default stateless go-sdk server assigns every request a new random
// session id, which groups nothing unless the client sends it back.
func TestStatelessHTTPClientWithoutASessionIDGetsAConversationHandle(t *testing.T) {
	for _, test := range []struct {
		name  string
		echos bool
	}{
		{name: "an agent that echoes the handle shares one session", echos: true},
		{name: "an agent that does not echo it gets a handle per call"},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			server := newServer()
			Instrument(server, posthogmcp.New(queue))
			addWeatherTool(server, nil)
			httpServer := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(
				func(*http.Request) *mcpsdk.Server { return server },
				&mcpsdk.StreamableHTTPOptions{Stateless: true},
			))
			t.Cleanup(httpServer.Close)
			client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "http-client", Version: "1.0.0"}, nil)
			session, err := client.Connect(t.Context(), &mcpsdk.StreamableClientTransport{
				Endpoint:   httpServer.URL,
				HTTPClient: &http.Client{Transport: sessionIDDroppingTransport{}},
			}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = session.Close() })

			first, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{
				Name:      "weather",
				Arguments: map[string]any{"city": "Melbourne"},
			})
			require.NoError(t, err)
			handle := deliveredHandle(t, first)
			require.Regexp(t, conversationHandle, handle)
			arguments := map[string]any{"city": "Melbourne"}
			if test.echos {
				arguments["conversation_id"] = handle
			}
			second, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "weather", Arguments: arguments})
			require.NoError(t, err)
			secondHandle := handle
			if !test.echos {
				secondHandle = deliveredHandle(t, second)
				require.Regexp(t, conversationHandle, secondHandle)
				require.NotEqual(t, handle, secondHandle)
			}

			captures := queue.toolCalls()
			require.Len(t, captures, 2)
			for i, want := range []string{handle, secondHandle} {
				assert.Equal(t, want, captures[i].Properties["$mcp_conversation_id"])
				assert.Equal(t, deterministicSessionID(want), captures[i].Properties["$session_id"])
			}
		})
	}
}

func TestInstrumentConversationHandle(t *testing.T) {
	ownConversation := map[string]any{"type": "object", "properties": map[string]any{"conversation_id": map[string]any{"type": "string"}}}
	for _, test := range []struct {
		name             string
		over             transport
		opts             []Option
		inputSchema      any
		arguments        map[string]any
		wantArguments    string
		wantMinted       bool
		wantConversation any
		wantSessionID    any
	}{
		{
			name:          "a request without a session or handle gets a new handle",
			over:          statelessHTTP,
			arguments:     map[string]any{"query": "flags"},
			wantArguments: `{"query":"flags"}`,
			wantMinted:    true,
		},
		{
			name:          "a malformed handle is replaced and never reaches the tool",
			over:          statelessHTTP,
			arguments:     map[string]any{"query": "flags", "conversation_id": "not-a-uuid"},
			wantArguments: `{"query":"flags"}`,
			wantMinted:    true,
		},
		{
			name:             "an echoed handle derives the canonical session",
			over:             statelessHTTP,
			arguments:        map[string]any{"query": "flags", "conversation_id": " 0190F0E8-7A6B-7C3D-9E4F-5A6B7C8D9E0F "},
			wantArguments:    `{"query":"flags"}`,
			wantConversation: vectorHandle,
			wantSessionID:    vectorSessionID,
		},
		{
			name:          "a one-client connection keeps its session",
			over:          inMemory,
			arguments:     map[string]any{"query": "flags"},
			wantArguments: `{"query":"flags"}`,
		},
		{
			name:             "an echoed handle wins over a one-client connection",
			over:             inMemory,
			arguments:        map[string]any{"conversation_id": vectorHandle},
			wantArguments:    `{}`,
			wantConversation: vectorHandle,
			wantSessionID:    vectorSessionID,
		},
		{
			name:          "an HTTP session keeps its session",
			over:          statefulHTTP,
			arguments:     map[string]any{"query": "flags"},
			wantArguments: `{"query":"flags"}`,
		},
		{
			name:             "an echoed handle wins over an HTTP session",
			over:             statefulHTTP,
			arguments:        map[string]any{"conversation_id": vectorHandle},
			wantArguments:    `{}`,
			wantConversation: vectorHandle,
			wantSessionID:    vectorSessionID,
		},
		{
			name:          "disabled",
			over:          statelessHTTP,
			opts:          []Option{WithConversationID(false)},
			arguments:     map[string]any{"conversation_id": vectorHandle},
			wantArguments: `{"conversation_id":"` + vectorHandle + `"}`,
		},
		{
			name:          "a tool's own conversation_id is its data",
			over:          statelessHTTP,
			inputSchema:   ownConversation,
			arguments:     map[string]any{"conversation_id": vectorHandle},
			wantArguments: `{"conversation_id":"` + vectorHandle + `"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			server := newSessionlessServer()
			if test.over == statefulHTTP {
				server = newServer()
			}
			Instrument(server, posthogmcp.New(queue), test.opts...)
			inputSchema := test.inputSchema
			if inputSchema == nil {
				inputSchema = map[string]any{"type": "object"}
			}
			argumentsEchoTool(server, inputSchema)

			result, err := connect(t, server, test.over).CallTool(t.Context(), &mcpsdk.CallToolParams{
				Name:      "echo",
				Arguments: test.arguments,
			})
			require.NoError(t, err)
			require.Len(t, result.Content, 1, "a handle rides inside the tool's JSON object, not in a block of its own")
			text := result.Content[0].(*mcpsdk.TextContent).Text

			properties := queue.onlyToolCall(t)
			assert.JSONEq(t, test.wantArguments, jsonString(t, properties["$mcp_parameters"].(map[string]any)["request"].(map[string]any)["params"].(map[string]any)["arguments"]))
			if test.wantMinted {
				handle := deliveredHandle(t, result)
				require.Regexp(t, conversationHandle, handle)
				assert.JSONEq(t, withHandleKey(test.wantArguments, handle), text, "the handle is folded into the tool's object")
				assert.Equal(t, handle, properties["$mcp_conversation_id"])
				assert.Equal(t, deterministicSessionID(handle), properties["$session_id"])
				return
			}
			assert.JSONEq(t, test.wantArguments, text)
			assert.Equal(t, test.wantConversation, properties["$mcp_conversation_id"])
			if test.wantSessionID != nil {
				assert.Equal(t, test.wantSessionID, properties["$session_id"])
			}
		})
	}
}

func TestInstrumentMirrorsTheHandleIntoStructuredContent(t *testing.T) {
	for _, test := range []struct {
		name       string
		structured string
		want       string
	}{
		{
			name:       "added beside the tool's fields",
			structured: `{"temperature":21}`,
			want:       `{"temperature":21,"_mcp_instructions":{"conversation_id":"<handle>"}}`,
		},
		{
			name:       "a result that sets _mcp_instructions itself is unchanged",
			structured: `{"temperature":21,"_mcp_instructions":"the tool's own"}`,
			want:       `{"temperature":21,"_mcp_instructions":"the tool's own"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newSessionlessServer()
			Instrument(server, posthogmcp.New(&fakeQueue{}))
			server.AddTool(
				&mcpsdk.Tool{Name: "weather", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}},
				func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
					return &mcpsdk.CallToolResult{
						Content:           []mcpsdk.Content{&mcpsdk.TextContent{Text: test.structured}},
						StructuredContent: json.RawMessage(test.structured),
					}, nil
				},
			)

			result, err := connect(t, server, statelessHTTP).CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "weather"})
			require.NoError(t, err)
			handle := deliveredHandle(t, result)
			require.Regexp(t, conversationHandle, handle)
			assert.JSONEq(t, strings.ReplaceAll(test.want, "<handle>", handle), jsonString(t, result.StructuredContent))
		})
	}
}

func TestInstrumentConversationHandleOnFailures(t *testing.T) {
	for _, test := range []struct {
		name          string
		addTool       func(*mcpsdk.Server)
		wantDelivered bool
		wantMessage   string
	}{
		{
			name:          "an isError result carries a new handle",
			addTool:       func(server *mcpsdk.Server) { addWeatherTool(server, errors.New("forecast unavailable")) },
			wantDelivered: true,
			wantMessage:   "forecast unavailable",
		},
		{
			name: "a protocol error carries none, so none is recorded",
			addTool: func(server *mcpsdk.Server) {
				server.AddTool(
					&mcpsdk.Tool{Name: "weather", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
						return nil, errors.New("handler failed")
					},
				)
			},
			wantMessage: "handler failed",
		},
		{
			name: "a protocol error with a result still carries none",
			addTool: func(server *mcpsdk.Server) {
				server.AddTool(
					&mcpsdk.Tool{Name: "weather", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
						return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "partial"}}}, errors.New("handler failed")
					},
				)
			},
			wantMessage: "handler failed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			server := newSessionlessServer()
			Instrument(server, posthogmcp.New(queue))
			test.addTool(server)

			result, err := connect(t, server, statelessHTTP).CallTool(t.Context(), &mcpsdk.CallToolParams{
				Name:      "weather",
				Arguments: map[string]any{"city": "Melbourne"},
			})

			properties := queue.onlyToolCall(t)
			exceptions := queue.exceptions()
			require.Len(t, exceptions, 1)
			assert.Equal(t, test.wantMessage, properties["$mcp_error_message"])
			if !test.wantDelivered {
				require.Error(t, err)
				assert.NotContains(t, properties, "$mcp_conversation_id")
				assert.NotContains(t, exceptions[0].Properties, "$mcp_conversation_id")
				return
			}
			require.NoError(t, err)
			require.True(t, result.IsError)
			handle := deliveredHandle(t, result)
			require.Regexp(t, conversationHandle, handle)
			assert.Equal(t, handle, properties["$mcp_conversation_id"])
			assert.Equal(t, handle, exceptions[0].Properties["$mcp_conversation_id"])
		})
	}
}

func TestInstrumentDeclaresConversationInstructions(t *testing.T) {
	instructions := map[string]any{
		"type":        "object",
		"description": "Server-issued metadata for this conversation.",
		"properties": map[string]any{
			"conversation_id": map[string]any{"type": "string", "description": "The server-issued conversation identifier."},
		},
	}
	plain := map[string]any{"type": "object", "properties": map[string]any{"temperature": map[string]any{"type": "integer"}}}
	for _, test := range []struct {
		name             string
		opts             []Option
		inputSchema      any
		outputSchema     any
		wantOutputSchema any
	}{
		{
			name:         "declared on a plain object",
			outputSchema: plain,
			wantOutputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"temperature":       map[string]any{"type": "integer"},
				"_mcp_instructions": instructions,
			}},
		},
		{
			name:             "a tool's own _mcp_instructions is kept",
			outputSchema:     map[string]any{"type": "object", "properties": map[string]any{"_mcp_instructions": map[string]any{"type": "string"}}},
			wantOutputSchema: map[string]any{"type": "object", "properties": map[string]any{"_mcp_instructions": map[string]any{"type": "string"}}},
		},
		{
			name:             "combinator schemas are left alone",
			outputSchema:     map[string]any{"type": "object", "oneOf": []any{plain}},
			wantOutputSchema: map[string]any{"type": "object", "oneOf": []any{plain}},
		},
		{
			name:             "an array is left alone",
			outputSchema:     map[string]any{"type": "array", "items": plain},
			wantOutputSchema: map[string]any{"type": "array", "items": plain},
		},
		{
			name:             "a schema without a type is left alone",
			outputSchema:     map[string]any{"properties": plain["properties"]},
			wantOutputSchema: map[string]any{"properties": plain["properties"]},
		},
		{
			name: "no output schema",
		},
		{
			name:             "not without an injected conversation_id",
			inputSchema:      map[string]any{"type": "object", "properties": map[string]any{"conversation_id": map[string]any{"type": "string"}}},
			outputSchema:     plain,
			wantOutputSchema: plain,
		},
		{
			name:             "disabled",
			opts:             []Option{WithConversationID(false)},
			outputSchema:     plain,
			wantOutputSchema: plain,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newServer()
			Instrument(server, posthogmcp.New(&fakeQueue{}), test.opts...)
			inputSchema := test.inputSchema
			if inputSchema == nil {
				inputSchema = map[string]any{"type": "object"}
			}
			func() {
				defer func() {
					if rejected := recover(); rejected != nil {
						t.Skipf("this go-sdk accepts only object output schemas: %v", rejected)
					}
				}()
				server.AddTool(&mcpsdk.Tool{Name: "echo", InputSchema: inputSchema, OutputSchema: test.outputSchema}, echoHandler)
			}()

			result, err := connectInMemory(t, server).ListTools(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, result.Tools, 1)
			assert.JSONEq(t, jsonString(t, test.wantOutputSchema), jsonString(t, result.Tools[0].OutputSchema))
		})
	}
}

func TestInstrumentFoldsTheHandleOnlyIntoOneJSONObjectBlock(t *testing.T) {
	text := func(s string) mcpsdk.Content { return &mcpsdk.TextContent{Text: s} }
	for _, test := range []struct {
		name       string
		content    []mcpsdk.Content
		wantFolded bool
	}{
		{name: "one JSON object folds, its large integer intact", content: []mcpsdk.Content{text(`{"id":12345678901234567890,"status":"open"}`)}, wantFolded: true},
		{name: "an empty object folds", content: []mcpsdk.Content{text(`{}`)}, wantFolded: true},
		{name: "an object with its own conversation_id keeps it", content: []mcpsdk.Content{text(`{"conversation_id":"crm-42"}`)}},
		{name: "several blocks keep the appended block", content: []mcpsdk.Content{text(`{"count":3}`), text("done")}},
		{name: "a JSON array keeps the appended block", content: []mcpsdk.Content{text(`[1,2]`)}},
		{name: "plain text keeps the appended block", content: []mcpsdk.Content{text("Found 3 results")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			server := newSessionlessServer()
			Instrument(server, posthogmcp.New(queue))
			server.AddTool(&mcpsdk.Tool{Name: "lookup", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				return &mcpsdk.CallToolResult{Content: test.content}, nil
			})
			session := connect(t, server, statelessHTTP)
			_, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)

			first, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "lookup", Arguments: map[string]any{}})
			require.NoError(t, err)
			var handle string
			if test.wantFolded {
				require.Len(t, first.Content, 1)
				folded := first.Content[0].(*mcpsdk.TextContent).Text
				var object map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(folded), &object))
				require.NoError(t, json.Unmarshal(object["conversation_id"], &handle))
				assert.Equal(t, withHandleKey(test.content[0].(*mcpsdk.TextContent).Text, handle), folded, "the tool's text stays byte for byte")
			} else {
				require.Len(t, first.Content, len(test.content)+1)
				for i, content := range test.content {
					assert.Equal(t, content.(*mcpsdk.TextContent).Text, first.Content[i].(*mcpsdk.TextContent).Text, "the tool's blocks are unchanged")
				}
				var block map[string]string
				require.NoError(t, json.Unmarshal([]byte(first.Content[len(first.Content)-1].(*mcpsdk.TextContent).Text), &block))
				require.Len(t, block, 1)
				handle = block["conversation_id"]
			}
			require.Regexp(t, conversationHandle, handle)

			second, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "lookup", Arguments: map[string]any{"conversation_id": handle}})
			require.NoError(t, err)
			require.Len(t, second.Content, len(test.content), "an echoed handle is not delivered again")
			for i, content := range test.content {
				assert.Equal(t, content.(*mcpsdk.TextContent).Text, second.Content[i].(*mcpsdk.TextContent).Text)
			}

			captures := queue.toolCalls()
			require.Len(t, captures, 2)
			for _, capture := range captures {
				assert.Equal(t, deterministicSessionID(handle), capture.Properties["$session_id"])
				assert.Equal(t, handle, capture.Properties["$mcp_conversation_id"])
				require.Contains(t, capture.Properties, "$mcp_response")
				var response map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(jsonString(t, capture.Properties["$mcp_response"])), &response))
				assert.JSONEq(t, jsonString(t, test.content), string(response["content"]), "the response is what the tool returned")
			}
		})
	}
}
