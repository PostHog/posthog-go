package posthogmcpgo

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	chatGPTUserAgent = "openai-mcp/1.0.0 (ChatGPT)"
	chatGPTSession   = "ses_2f5d35b7108d17c807766f2f769a1e8c"
	codexSession     = "ses_0fdf126b8e2c1f9689ca12f3dd3383e6"
	vsCodeSession    = "ses_0571acb894e6753d33e37e5c2b327c59"
	openAISession    = "ses_2f5d376a108d1c81981437baef65d7fd"
	claudeSession    = "ses_c17a08a8c1b6d9f73938338cab87f78f"
	cursorSession    = "ses_881d659a466ca5f7ff38c86ae42f638f"
)

func connectHTTPAs(t *testing.T, s *server.MCPServer, userAgent, clientName string, opts ...server.StreamableHTTPOption) *client.Client {
	t.Helper()
	httpServer := newStreamableHTTPServer(t, s, opts...)
	c, err := client.NewStreamableHttpClient(httpServer.URL+"/mcp",
		transport.WithHTTPHeaders(map[string]string{"User-Agent": userAgent}))
	require.NoError(t, err)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Close() })
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: clientName, Version: "1.0.0"}
	_, err = c.Initialize(t.Context(), init)
	require.NoError(t, err)
	return c
}

func callWithMeta(t *testing.T, c *client.Client, meta map[string]any) error {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = "weather"
	req.Params.Arguments = map[string]any{"city": "Melbourne"}
	if meta != nil {
		req.Params.Meta = &mcp.Meta{AdditionalFields: meta}
	}
	_, err := c.CallTool(t.Context(), req)
	return err
}

func TestClientConversationIDs(t *testing.T) {
	const generated = "generated"
	stateless := server.WithStateLess(true)
	for _, test := range []struct {
		name        string
		userAgent   string
		clientName  string
		stateful    bool
		meta        map[string]any
		wantSession string
		wantSource  string
	}{
		{name: "a chatgpt id sets the session", userAgent: chatGPTUserAgent, meta: map[string]any{"openai/session": "v1/conv-example-0001"}, wantSession: chatGPTSession, wantSource: "client_metadata"},
		{name: "a chatgpt id wins over a transport session", userAgent: chatGPTUserAgent, stateful: true, meta: map[string]any{"openai/session": "v1/conv-example-0001"}, wantSession: chatGPTSession, wantSource: "client_metadata"},
		{name: "an invalid chatgpt id is a fresh session", userAgent: chatGPTUserAgent, meta: map[string]any{"openai/session": ""}, wantSession: generated, wantSource: "generated"},
		{name: "a codex id sets the session", userAgent: "codex-mcp-client/0.50.0", meta: map[string]any{"sessionId": "019A4F2E-1C3D-7B8A-9E0F-1A2B3C4D5E6F"}, wantSession: codexSession, wantSource: "client_metadata"},
		{name: "a vs code id sets the session by client name", clientName: "Visual Studio Code", stateful: true, meta: map[string]any{"vscode.conversationId": "3f1c2b7e-8d4a-4c6b-9a1e-5f2d7c8b9a0e"}, wantSession: vsCodeSession, wantSource: "client_metadata"},
		{name: "an other openai id sets the session", userAgent: "openai-mcp/1.0.0 (Codex)", meta: map[string]any{"openai/session": "v1/conv-example-0002"}, wantSession: openAISession, wantSource: "client_metadata"},
		{name: "a claude.ai id sets the session", userAgent: "Claude-User", meta: map[string]any{"com.anthropic/session": "conv-example-0003"}, wantSession: claudeSession, wantSource: "client_metadata"},
		{name: "a cursor id sets the session", userAgent: "Cursor/2.0.0", meta: map[string]any{"gen_ai.conversation.id": "conv-example-0004"}, wantSession: cursorSession, wantSource: "client_metadata"},
		{name: "a key is read only from the client that defines it", userAgent: "example-client/1.0", meta: map[string]any{"sessionId": "019a4f2e-1c3d-7b8a-9e0f-1a2b3c4d5e6f", "openai/session": "v1/conv-example-0001"}, wantSession: "handle", wantSource: "conversation"},
		{name: "a transport session", userAgent: "example-client/1.0", stateful: true, wantSession: "transport", wantSource: "transport"},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			var opts []server.StreamableHTTPOption
			if !test.stateful {
				opts = append(opts, stateless)
			}
			clientName := test.clientName
			if clientName == "" {
				clientName = "test-client"
			}
			c := connectHTTPAs(t, newInstrumentedServer(queue, weatherTool(), &weatherHandler{}), test.userAgent, clientName, opts...)
			require.NoError(t, callWithMeta(t, c, test.meta))

			properties := queue.onlyToolCall(t)
			assert.Equal(t, test.wantSource, properties["$mcp_session_source"])
			switch test.wantSession {
			case generated:
				assert.Regexp(t, generatedSessionID, properties["$session_id"])
			case "handle":
				handle, _ := properties["$mcp_conversation_id"].(string)
				assert.Equal(t, posthogmcp.ConversationSessionID(handle), properties["$session_id"])
			case "transport":
				assert.Equal(t, posthogmcp.TransportSessionID(c.GetSessionId()), properties["$session_id"])
			default:
				assert.Equal(t, test.wantSession, properties["$session_id"])
			}
		})
	}
}

func TestOneClientConnectionsAreGenerated(t *testing.T) {
	queue := &fakeQueue{}
	c := connectInProcess(t, newInstrumentedServer(queue, weatherTool(), &weatherHandler{}))
	require.NoError(t, callWithMeta(t, c, nil))
	assert.Equal(t, "generated", queue.onlyToolCall(t)["$mcp_session_source"])
}

func TestCustomEventsKeepTheirCallsSession(t *testing.T) {
	const otherUserAgent = "example-client/1.0"
	for _, test := range []struct {
		name               string
		middlewareCaptures bool
	}{
		{name: "hooks capture"},
		{name: "middleware captures", middlewareCaptures: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			release := map[string]chan struct{}{chatGPTUserAgent: make(chan struct{}), otherUserAgent: make(chan struct{})}
			var mu sync.Mutex
			scopes := map[string]posthog.RequestContext{}
			opts := []server.ServerOption{
				Instrument(posthogmcp.New(queue), WithIdentity(func(_ context.Context, req mcp.CallToolRequest) (Identity, error) {
					return Identity{DistinctID: req.Header.Get("User-Agent")}, nil
				})),
			}
			if test.middlewareCaptures {
				opts = append(opts, server.WithHooks(&server.Hooks{}))
			}
			s := server.NewMCPServer("weather-server", "1.2.3", opts...)
			s.AddTool(weatherTool(), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				userAgent := req.Header.Get("User-Agent")
				<-release[userAgent]
				scope, _ := posthog.RequestContextFromContext(ctx)
				mu.Lock()
				scopes[userAgent] = scope
				mu.Unlock()
				return mcp.NewToolResultText("sunny"), nil
			})
			first := connectHTTPAs(t, s, chatGPTUserAgent, "test-client", server.WithStateLess(true))
			second := connectHTTPAs(t, s, otherUserAgent, "test-client", server.WithStateLess(true))

			firstDone := make(chan error)
			go func() { firstDone <- callWithMeta(t, first, map[string]any{"openai/session": "v1/conv-example-0001"}) }()
			secondDone := make(chan error)
			go func() { secondDone <- callWithMeta(t, second, nil) }()
			close(release[otherUserAgent])
			require.NoError(t, <-secondDone)
			close(release[chatGPTUserAgent])
			require.NoError(t, <-firstDone)

			captures := queue.toolCalls()
			require.Len(t, captures, 2)
			for _, capture := range captures {
				scope := scopes[capture.DistinctId]
				assert.Equal(t, capture.Properties["$session_id"], scope.SessionId, capture.DistinctId)
				assert.Equal(t, capture.DistinctId, scope.DistinctId)
				assert.Equal(t, capture.Properties["$mcp_session_source"], scope.Properties["$mcp_session_source"])
			}
			assert.Equal(t, chatGPTSession, scopes[chatGPTUserAgent].SessionId)
		})
	}
}

func TestAnonymousCustomEventsUseTheCallsDistinctID(t *testing.T) {
	for _, test := range []struct {
		name           string
		hostDistinctID string
	}{
		{name: "the call's session is the distinct id"},
		{name: "a host distinct id is kept", hostDistinctID: "host-user"},
	} {
		t.Run(test.name, func(t *testing.T) {
			queue := &fakeQueue{}
			host := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
				return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return next(posthog.WithRequestContext(ctx, posthog.RequestContext{DistinctId: test.hostDistinctID}), req)
				}
			})
			s := server.NewMCPServer("weather-server", "1.2.3", host, Instrument(posthogmcp.New(queue)))
			var scope posthog.RequestContext
			s.AddTool(weatherTool(), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				scope, _ = posthog.RequestContextFromContext(ctx)
				return mcp.NewToolResultText("sunny"), nil
			})
			require.NoError(t, callWithMeta(t, connectInProcess(t, s), nil))

			if test.hostDistinctID != "" {
				assert.Equal(t, test.hostDistinctID, scope.DistinctId)
				assert.NotContains(t, scope.Options, "process_person_profile")
				return
			}
			assert.Equal(t, queue.onlyToolCall(t)["$session_id"], scope.DistinctId)
			assert.Equal(t, false, scope.Options["process_person_profile"])
		})
	}
}

func TestCustomEventsKeepTheirCallsSessionWhenMiddlewareReplacesHeaders(t *testing.T) {
	queue := &fakeQueue{}
	cloneHeaders := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			req.Header = req.Header.Clone()
			return next(ctx, req)
		}
	})
	s := server.NewMCPServer("weather-server", "1.2.3", cloneHeaders, Instrument(posthogmcp.New(queue)))
	var scope posthog.RequestContext
	s.AddTool(weatherTool(), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		scope, _ = posthog.RequestContextFromContext(ctx)
		return mcp.NewToolResultText("sunny"), nil
	})
	c := connectHTTPAs(t, s, chatGPTUserAgent, "test-client", server.WithStateLess(true))
	require.NoError(t, callWithMeta(t, c, map[string]any{"openai/session": "v1/conv-example-0001"}))

	assert.Equal(t, chatGPTSession, scope.SessionId)
	assert.Equal(t, queue.onlyToolCall(t)["$session_id"], scope.SessionId)
}

// Two overlapping calls in one session behind middleware that replaces the
// headers: call A looks itself up after call B arrived, and still gets its own
// session.
func TestOverlappingCallsKeepTheirOwnScopeWhenMiddlewareReplacesHeaders(t *testing.T) {
	queue := &fakeQueue{}
	bArrived := make(chan struct{})
	outer := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			req.Header = req.Header.Clone()
			if req.GetString("city", "") == "A" {
				<-bArrived
			} else {
				close(bArrived)
			}
			return next(ctx, req)
		}
	})
	s := server.NewMCPServer("weather-server", "1.2.3", outer, Instrument(posthogmcp.New(queue)))
	var mu sync.Mutex
	scopes := map[string]posthog.RequestContext{}
	s.AddTool(weatherTool(), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		scope, _ := posthog.RequestContextFromContext(ctx)
		mu.Lock()
		scopes[req.GetString("city", "")] = scope
		mu.Unlock()
		return mcp.NewToolResultText("sunny"), nil
	})
	c := connectHTTPAs(t, s, "codex-mcp-client/0.50.0", "test-client")
	call := func(city, sessionID string) error {
		req := mcp.CallToolRequest{}
		req.Params.Name = "weather"
		req.Params.Arguments = map[string]any{"city": city}
		req.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{"sessionId": sessionID}}
		_, err := c.CallTool(t.Context(), req)
		return err
	}
	const a, b = "019a4f2e-1c3d-7b8a-9e0f-1a2b3c4d5e6f", "019a4f2e-1c3d-7b8a-9e0f-1a2b3c4d5e70"
	done := make(chan error)
	go func() { done <- call("A", a) }()
	go func() { done <- call("B", b) }()
	require.NoError(t, <-done)
	require.NoError(t, <-done)

	assert.Equal(t, codexSession, scopes["A"].SessionId, "call A keeps its own session")
	assert.Equal(t, posthogmcp.ReadClientConversation("codex-mcp-client/0.50.0", "", map[string]any{"sessionId": b}).SessionID, scopes["B"].SessionId)
}

func TestAHandlerWithNoMatchingCallGetsNoScope(t *testing.T) {
	queue := &fakeQueue{}
	outer := server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			req.Header = req.Header.Clone()
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return next(ctx, req)
		}
	})
	s := server.NewMCPServer("weather-server", "1.2.3", outer, Instrument(posthogmcp.New(queue)))
	var scoped bool
	s.AddTool(weatherTool(), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, scoped = posthog.RequestContextFromContext(ctx)
		return mcp.NewToolResultText("sunny"), nil
	})
	c := connectHTTPAs(t, s, chatGPTUserAgent, "test-client", server.WithStateLess(true))
	require.NoError(t, callWithMeta(t, c, map[string]any{"openai/session": "v1/conv-example-0001"}))

	assert.False(t, scoped, "no call scope rather than another call's")
	assert.Equal(t, chatGPTSession, queue.onlyToolCall(t)["$session_id"], "the call itself is still captured")
}

// tokenSessions issues a PostHog session token as every Mcp-Session-Id, as a
// server in another language behind the same endpoint would.
type tokenSessions struct{ token string }

func (s tokenSessions) Generate() string             { return s.token }
func (tokenSessions) Validate(string) (bool, error)  { return false, nil }
func (tokenSessions) Terminate(string) (bool, error) { return false, nil }

func TestASessionTokenGivesItsSessionAndClient(t *testing.T) {
	const token = "eyJzaWQiOiJzZXNfeCIsImNuIjoiQ29kZXgiLCJjdiI6IjAuNTAuMCIsInB2IjoiMjAyNS0xMS0yNSJ9"
	queue := &fakeQueue{}
	s := newInstrumentedServer(queue, weatherTool(), &weatherHandler{})
	c := connectHTTPAs(t, s, "example-client/1.0", "", server.WithSessionIdManager(tokenSessions{token}))
	require.NoError(t, callWithMeta(t, c, nil))

	properties := queue.onlyToolCall(t)
	assert.Equal(t, "ses_x", properties["$session_id"])
	assert.Equal(t, "transport", properties["$mcp_session_source"])
	assert.Equal(t, "Codex", properties["$mcp_client_name"])
	assert.Equal(t, "0.50.0", properties["$mcp_client_version"])
	assert.Equal(t, "2025-11-25", properties["$mcp_protocol_version"])
}

func TestAReplayedTokenKeepsItsClientOnAStatelessServer(t *testing.T) {
	// {"sid":"ses_x","cn":"Codex","cv":"0.50.0","pv":"2025-06-18"}, with no Mcp-Protocol-Version
	// header to stand in for the token's protocol version.
	const token = "eyJzaWQiOiJzZXNfeCIsImNuIjoiQ29kZXgiLCJjdiI6IjAuNTAuMCIsInB2IjoiMjAyNS0wNi0xOCJ9"
	queue := &fakeQueue{}
	s := newInstrumentedServer(queue, weatherTool(), &weatherHandler{})
	httpServer := newStreamableHTTPServer(t, s, server.WithStateLess(true))

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather","arguments":{"city":"Melbourne"}}}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Session-Id", token)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	_ = response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)

	properties := queue.onlyToolCall(t)
	assert.Equal(t, "ses_x", properties["$session_id"])
	assert.Equal(t, "transport", properties["$mcp_session_source"])
	assert.Equal(t, "Codex", properties["$mcp_client_name"])
	assert.Equal(t, "0.50.0", properties["$mcp_client_version"])
	assert.Equal(t, "2025-06-18", properties["$mcp_protocol_version"])
}

func TestTheRequestsOwnClientInfoIdentifiesTheClient(t *testing.T) {
	queue := &fakeQueue{}
	s := newInstrumentedServer(queue, weatherTool(), &weatherHandler{})
	c := connectHTTPAs(t, s, "example-client/1.0", "test-client", server.WithStateLess(true))
	require.NoError(t, callWithMeta(t, c, map[string]any{
		"io.modelcontextprotocol/clientInfo":      map[string]any{"name": "Visual Studio Code", "version": "1.105.0"},
		"io.modelcontextprotocol/protocolVersion": "2026-01-01",
		"vscode.conversationId":                   "3f1c2b7e-8d4a-4c6b-9a1e-5f2d7c8b9a0e",
	}))

	properties := queue.onlyToolCall(t)
	assert.Equal(t, "Visual Studio Code", properties["$mcp_client_name"])
	assert.Equal(t, "1.105.0", properties["$mcp_client_version"])
	assert.Equal(t, "2026-01-01", properties["$mcp_protocol_version"], "the request's own version outranks the Mcp-Protocol-Version header")
	assert.Equal(t, vsCodeSession, properties["$session_id"])
}
