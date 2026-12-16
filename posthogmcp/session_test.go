package posthogmcp

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Expected values come from posthog-js's deterministicPrefixedId.
func TestDeriveSessionIDMatchesReference(t *testing.T) {
	for input, want := range map[string]string{
		"0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f": "ses_6df45f0102a182bcd5e8dd5dad6c65a0",
		"session-123":                          "ses_346bdc9a6b5cb06913bb476a65021eb5",
		"":                                     "ses_84222325cbf29ce4805967715e2fab98",
		"é-ünï":                                "ses_f52aeeca2d955f05d88a791a4ead6a71",
	} {
		assert.Equal(t, want, deriveSessionID(input), "input %q", input)
	}
}

func TestReadClientConversation(t *testing.T) {
	const (
		chatGPT   = "openai-mcp/1.0.0 (ChatGPT)"
		codex     = "codex-mcp-client/0.50.0"
		vsCode    = "Visual Studio Code/1.105.0"
		chatGPTID = "ses_2f5d35b7108d17c807766f2f769a1e8c"
		codexID   = "ses_0fdf126b8e2c1f9689ca12f3dd3383e6"
		vsCodeID  = "ses_0571acb894e6753d33e37e5c2b327c59"
		codexUUID = "019a4f2e-1c3d-7b8a-9e0f-1a2b3c4d5e6f"

		openAI       = "openai-mcp/1.0.0"
		claudeAI     = "Claude-User"
		cursor       = "Cursor/2.0.0"
		openAIID     = "ses_2f5d376a108d1c81981437baef65d7fd"
		claudeID     = "ses_c17a08a8c1b6d9f73938338cab87f78f"
		claudeLongID = "ses_fb723fab90ff245e513b2b33fb55249e"
		cursorID     = "ses_881d659a466ca5f7ff38c86ae42f638f"
		openAIValue  = "v1/conv-example-0002"
		claudeValue  = "conv-example-0003"
		cursorValue  = "conv-example-0004"
	)
	for _, test := range []struct {
		name       string
		userAgent  string
		clientName string
		meta       map[string]any
		want       ClientConversation
	}{
		{name: "chatgpt session", userAgent: chatGPT, meta: map[string]any{"openai/session": "v1/conv-example-0001"}, want: ClientConversation{SessionID: chatGPTID, HandleFree: true}},
		{name: "chatgpt user agent with a platform", userAgent: "openai-mcp/1.0.0 ( chatgpt; web)", meta: map[string]any{"openai/session": "v1/conv-example-0001"}, want: ClientConversation{SessionID: chatGPTID, HandleFree: true}},
		{name: "chatgpt user agent in another case", userAgent: "OPENAI-MCP/1.0.0 (CHATGPT)", meta: map[string]any{"openai/session": "v1/conv-example-0001"}, want: ClientConversation{SessionID: chatGPTID, HandleFree: true}},
		{name: "chatgpt without its id is still handle-free", userAgent: chatGPT, want: ClientConversation{HandleFree: true}},
		{name: "chatgpt empty id", userAgent: chatGPT, meta: map[string]any{"openai/session": ""}, want: ClientConversation{HandleFree: true}},
		{name: "chatgpt 128 characters", userAgent: chatGPT, meta: map[string]any{"openai/session": strings.Repeat("a", 128)}, want: ClientConversation{SessionID: deriveSessionID("openai/session:" + strings.Repeat("a", 128)), HandleFree: true}},
		{name: "chatgpt 129 characters", userAgent: chatGPT, meta: map[string]any{"openai/session": strings.Repeat("a", 129)}, want: ClientConversation{HandleFree: true}},
		{name: "chatgpt non-printable", userAgent: chatGPT, meta: map[string]any{"openai/session": "conv\n1"}, want: ClientConversation{HandleFree: true}},
		{name: "chatgpt non-ascii", userAgent: chatGPT, meta: map[string]any{"openai/session": "conv-é"}, want: ClientConversation{HandleFree: true}},
		{name: "chatgpt non-string", userAgent: chatGPT, meta: map[string]any{"openai/session": 42}, want: ClientConversation{HandleFree: true}},
		{name: "other openai client", userAgent: openAI, meta: map[string]any{"openai/session": openAIValue}, want: ClientConversation{SessionID: openAIID}},
		{name: "codex agent of openai-mcp", userAgent: "openai-mcp/1.0.0 (Codex)", meta: map[string]any{"openai/session": openAIValue}, want: ClientConversation{SessionID: openAIID}},
		{name: "chatgpt agent", userAgent: "openai-mcp/1.0.0 (ChatGPT-Agent)", meta: map[string]any{"openai/session": openAIValue}, want: ClientConversation{SessionID: openAIID}},
		{name: "other openai client without its id keeps the handle", userAgent: openAI},
		{name: "other openai client never reads sessionId", userAgent: openAI, clientName: "codex-mcp-client", meta: map[string]any{"sessionId": codexUUID}},
		{name: "claude.ai user agent", userAgent: claudeAI, meta: map[string]any{"com.anthropic/session": claudeValue}, want: ClientConversation{SessionID: claudeID}},
		{name: "claude code user agent", userAgent: "claude-code/2.0.0", meta: map[string]any{"com.anthropic/session": claudeValue}, want: ClientConversation{SessionID: claudeID}},
		{name: "claude.ai client name", clientName: "Anthropic/ClaudeAI", meta: map[string]any{"com.anthropic/session": claudeValue}, want: ClientConversation{SessionID: claudeID}},
		{name: "claude code client name", clientName: "claude-code", meta: map[string]any{"com.anthropic/session": claudeValue}, want: ClientConversation{SessionID: claudeID}},
		{name: "claude.ai user agent is matched whole", userAgent: "Claude-User-Agent/1.0", meta: map[string]any{"com.anthropic/session": claudeValue}},
		{name: "claude 128 characters", userAgent: claudeAI, meta: map[string]any{"com.anthropic/session": strings.Repeat("x", 128)}, want: ClientConversation{SessionID: claudeLongID}},
		{name: "claude 129 characters", userAgent: claudeAI, meta: map[string]any{"com.anthropic/session": strings.Repeat("x", 129)}},
		{name: "claude reads only its own key", userAgent: claudeAI, meta: map[string]any{"gen_ai.conversation.id": cursorValue}},
		{name: "cursor user agent", userAgent: cursor, meta: map[string]any{"gen_ai.conversation.id": cursorValue}, want: ClientConversation{SessionID: cursorID}},
		{name: "cursor client name", clientName: "Cursor", meta: map[string]any{"gen_ai.conversation.id": cursorValue}, want: ClientConversation{SessionID: cursorID}},
		{name: "cursor vs code client name", clientName: "cursor-vscode", meta: map[string]any{"gen_ai.conversation.id": cursorValue}, want: ClientConversation{SessionID: cursorID}},
		{name: "cursor non-printable", userAgent: cursor, meta: map[string]any{"gen_ai.conversation.id": "conv\n4"}},
		{name: "cursor reads only its own key", userAgent: cursor, meta: map[string]any{"com.anthropic/session": claudeValue}},
		{name: "chatgpt not at the start", userAgent: "Mozilla/5.0 openai-mcp/1.0.0 (ChatGPT)", meta: map[string]any{"openai/session": "v1/conv-example-0001"}},
		{name: "chatgpt client name alone", clientName: "ChatGPT", meta: map[string]any{"openai/session": "v1/conv-example-0001"}},
		{name: "codex user agent", userAgent: codex, meta: map[string]any{"sessionId": "019A4F2E-1C3D-7B8A-9E0F-1A2B3C4D5E6F"}, want: ClientConversation{SessionID: codexID}},
		{name: "codex client name", clientName: "Codex-MCP-Client", meta: map[string]any{"sessionId": codexUUID}, want: ClientConversation{SessionID: codexID}},
		{name: "codex invalid id", userAgent: codex, meta: map[string]any{"sessionId": "not-a-uuid"}},
		{name: "codex nil uuid", userAgent: codex, meta: map[string]any{"sessionId": "00000000-0000-0000-0000-000000000000"}},
		{name: "codex braced uuid", userAgent: codex, meta: map[string]any{"sessionId": "{" + codexUUID + "}"}},
		{name: "codex reads only its own key", userAgent: codex, meta: map[string]any{"vscode.conversationId": codexUUID}},
		{name: "vs code client name", clientName: "Visual Studio Code", meta: map[string]any{"vscode.conversationId": "3f1c2b7e-8d4a-4c6b-9a1e-5f2d7c8b9a0e"}, want: ClientConversation{SessionID: vsCodeID}},
		{name: "vs code user agent", userAgent: vsCode, meta: map[string]any{"vscode.conversationId": "3f1c2b7e-8d4a-4c6b-9a1e-5f2d7c8b9a0e"}, want: ClientConversation{SessionID: vsCodeID}},
		{name: "vs code insiders", clientName: "visual studio code - insiders", meta: map[string]any{"vscode.conversationId": "3f1c2b7e-8d4a-4c6b-9a1e-5f2d7c8b9a0e"}, want: ClientConversation{SessionID: vsCodeID}},
		{name: "an unknown client's keys are not read", userAgent: "example-client/1.0", meta: map[string]any{"sessionId": codexUUID, "openai/session": "v1/conv-example-0001"}},
		{name: "the first recognizing row decides", userAgent: chatGPT, clientName: "codex-mcp-client", meta: map[string]any{"sessionId": codexUUID}, want: ClientConversation{HandleFree: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, ReadClientConversation(test.userAgent, test.clientName, test.meta))
		})
	}
}

func TestWithCallContext(t *testing.T) {
	for _, test := range []struct {
		name       string
		host       *posthog.RequestContext
		distinctID string
		want       posthog.RequestContext
	}{
		{
			name:       "an identified call",
			distinctID: "user_1",
			want:       posthog.RequestContext{DistinctId: "user_1", SessionId: "s1", Properties: posthog.Properties{"$session_id": "s1", "$mcp_session_source": "client_metadata"}},
		},
		{
			name: "an anonymous call is its session, without a person",
			want: posthog.RequestContext{DistinctId: "s1", SessionId: "s1", Properties: posthog.Properties{"$session_id": "s1", "$mcp_session_source": "client_metadata"}, Options: posthog.Options{"process_person_profile": false}},
		},
		{
			name: "the call's session replaces a host's $session_id property",
			host: &posthog.RequestContext{DistinctId: "host_user", Properties: posthog.Properties{"$session_id": "host_session"}},
			want: posthog.RequestContext{DistinctId: "host_user", SessionId: "s1", Properties: posthog.Properties{"$session_id": "s1", "$mcp_session_source": "client_metadata"}},
		},
		{
			name: "an anonymous call keeps the host's distinct id and its session",
			host: &posthog.RequestContext{DistinctId: "host_user", SessionId: "host_session"},
			want: posthog.RequestContext{DistinctId: "host_user", SessionId: "s1", Properties: posthog.Properties{"$session_id": "s1", "$mcp_session_source": "client_metadata"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.host != nil {
				ctx = posthog.WithRequestContext(ctx, *test.host)
			}
			got, ok := posthog.RequestContextFromContext(WithCallContext(ctx, "s1", SessionSourceClientMetadata, test.distinctID))
			require.True(t, ok)
			assert.Equal(t, test.want.DistinctId, got.DistinctId)
			assert.Equal(t, test.want.SessionId, got.SessionId)
			assert.Equal(t, test.want.Properties, got.Properties)
			assert.Equal(t, test.want.Options, got.Options)
		})
	}
}

func TestReadSessionToken(t *testing.T) {
	long := strings.Repeat("a", 129)
	encode := func(payload string) string { return base64.RawURLEncoding.EncodeToString([]byte(payload)) }
	for _, test := range []struct {
		name  string
		value string
		want  SessionToken
		ok    bool
	}{
		{name: "the spec's token", value: "eyJzaWQiOiJzZXNfZmlyc3QifQ", want: SessionToken{SessionID: "ses_first"}, ok: true},
		{name: "padding is accepted", value: "eyJzaWQiOiJzZXNfZmlyc3QifQ==", want: SessionToken{SessionID: "ses_first"}, ok: true},
		{name: "client fields", value: "eyJzaWQiOiJzZXNfeCIsImNuIjoiQ29kZXgiLCJjdiI6IjAuNTAuMCIsInB2IjoiMjAyNS0xMS0yNSJ9", want: SessionToken{SessionID: "ses_x", ClientName: "Codex", ClientVersion: "0.50.0", ProtocolVersion: "2025-11-25"}, ok: true},
		{name: "a go-sdk session id", value: "0P4SNSPWCF2KFZ4RSWDUKDIGRX"},
		{name: "a uuid", value: "019a4f2e-1c3d-7b8a-9e0f-1a2b3c4d5e6f"},
		{name: "no sid", value: encode(`{"cn":"Codex"}`)},
		{name: "a sid key in another case", value: encode(`{"SID":"ses_first"}`)},
		{name: "an empty sid", value: encode(`{"sid":""}`)},
		{name: "a non-string sid", value: encode(`{"sid":5}`)},
		{name: "a sid over 128 characters", value: encode(`{"sid":"` + long + `"}`)},
		{name: "not an object", value: encode(`["ses_first"]`)},
		{name: "over 4096 characters", value: encode(`{"sid":"ses_first","cn":"` + strings.Repeat("a", 4096) + `"}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := ReadSessionToken(test.value)
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestTransportSessionID(t *testing.T) {
	for name, tc := range map[string]struct{ id, want string }{
		"a token gives its sid unchanged": {"eyJzaWQiOiJzZXNfZmlyc3QifQ", "ses_first"},
		"any other id is derived":         {"session-123", "ses_346bdc9a6b5cb06913bb476a65021eb5"},
		"an absent id gives no session":   {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, TransportSessionID(tc.id))
		})
	}
}

func TestResolveClient(t *testing.T) {
	initialize := Client{Name: "initialize", Version: "1", ProtocolVersion: "2025-06-18"}
	token := SessionToken{SessionID: "s", ClientName: "token", ClientVersion: "2", ProtocolVersion: "2025-11-25"}
	meta := map[string]any{
		"io.modelcontextprotocol/clientInfo":      map[string]any{"name": "claude-code", "version": "2.1.0"},
		"io.modelcontextprotocol/protocolVersion": "2026-07-28",
	}
	for _, test := range []struct {
		name       string
		meta       map[string]any
		header     string
		token      SessionToken
		initialize Client
		want       Client
	}{
		{name: "the request's _meta wins", meta: meta, header: "2025-11-25", token: token, initialize: initialize, want: Client{Name: "claude-code", Version: "2.1.0", ProtocolVersion: "2026-07-28"}},
		{name: "then the protocol header and the token", header: "2025-11-25", token: token, initialize: initialize, want: Client{Name: "token", Version: "2", ProtocolVersion: "2025-11-25"}},
		{name: "then the token", token: token, initialize: initialize, want: Client{Name: "token", Version: "2", ProtocolVersion: "2025-11-25"}},
		{name: "then initialize", initialize: initialize, want: initialize},
		{name: "a client's name and version come from one source", meta: map[string]any{"io.modelcontextprotocol/clientInfo": map[string]any{"name": "claude-code"}}, token: token, want: Client{Name: "claude-code", ProtocolVersion: "2025-11-25"}},
		{name: "a malformed clientInfo is skipped", meta: map[string]any{"io.modelcontextprotocol/clientInfo": "claude-code"}, initialize: initialize, want: initialize},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, ResolveClient(test.meta, test.header, test.token, test.initialize))
		})
	}
}

func TestASessionTokenIgnoresOptionalFieldsThatAreNotStrings(t *testing.T) {
	for _, payload := range []string{`{"sid":"ses_x","cn":5}`, `{"sid":"ses_x","pv":20251125}`, `{"sid":"ses_x","cv":{"a":1}}`} {
		got, ok := ReadSessionToken(base64.RawURLEncoding.EncodeToString([]byte(payload)))
		assert.True(t, ok, payload)
		assert.Equal(t, SessionToken{SessionID: "ses_x"}, got, payload)
	}
}

func TestConversationSessionID(t *testing.T) {
	assert.Equal(t, "ses_6df45f0102a182bcd5e8dd5dad6c65a0", ConversationSessionID("0190F0E8-7A6B-7C3D-9E4F-5A6B7C8D9E0F"))
	assert.Empty(t, ConversationSessionID("not-a-handle"))
}
