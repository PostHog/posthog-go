package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capabilitiesMeta is a request _meta whose capabilities are the JSON object
// capabilities, decoded as a framework decodes it.
func capabilitiesMeta(t *testing.T, capabilities string) map[string]any {
	t.Helper()
	var meta map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"`+clientCapabilitiesMetaKey+`":`+capabilities+`}`), &meta))
	return meta
}

func TestClientCapabilityTokens(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities string
		want         []string
	}{
		// The spec's scenarios, and the cases the Python and TypeScript SDKs test.
		{
			name:         "the spec example",
			capabilities: `{"sampling": {"tools": {}}, "elicitation": {"form": {}, "url": {}}, "extensions": {"io.modelcontextprotocol/ui": {"mimeTypes": ["text/html"]}}, "roots": {"listChanged": true}}`,
			want:         []string{"elicitation", "elicitation.form", "elicitation.url", "extensions", "extensions.io.modelcontextprotocol/ui", "roots", "sampling", "sampling.tools"},
		},
		{name: "a bare elicitation declares form mode", capabilities: `{"elicitation": {}}`, want: []string{"elicitation", "elicitation.form"}},
		{name: "a URL-only elicitation does not", capabilities: `{"elicitation": {"url": {}}}`, want: []string{"elicitation", "elicitation.url"}},
		{name: "a setting inside elicitation is not form mode", capabilities: `{"elicitation": {"form": true}}`, want: []string{"elicitation"}},
		{name: "a non-object setting is not form mode either", capabilities: `{"elicitation": {"x": 1}}`, want: []string{"elicitation"}},
		{name: "an empty object declares nothing", capabilities: `{}`, want: []string{}},
		{name: "an unknown capability", capabilities: `{"futureThing": {"mode": {}}}`, want: []string{"futureThing", "futureThing.mode"}},
		{
			name:         "values that are not objects",
			capabilities: `{"a": true, "b": 1, "c": "x", "d": [{}], "e": null, "f": {"g": [], "h": null, "i": 2, "j": "y", "k": false}}`,
			want:         []string{"f"},
		},
		{name: "nothing deeper is read", capabilities: `{"a": {"b": {"c": {"d": {}}}}}`, want: []string{"a", "a.b"}},
		{name: "empty keys", capabilities: `{"": {}, "a": {"": {}}}`, want: []string{"a"}},
		{name: "only a top-level elicitation declares form mode", capabilities: `{"nested": {"elicitation": {}}}`, want: []string{"nested", "nested.elicitation"}},
		{name: "a key naming a child token is one token", capabilities: `{"a": {"b": {}}, "a.b": {}}`, want: []string{"a", "a.b"}},
		{name: "a duplicate key keeps its last value", capabilities: `{"a": {}, "a": 1, "b": 1, "b": {}}`, want: []string{"b"}},
		{
			name:         "keys that name object properties elsewhere are plain keys",
			capabilities: `{"__proto__": {"x": {}}, "constructor": {}, "toString": {"valueOf": {}}}`,
			want:         []string{"__proto__", "__proto__.x", "constructor", "toString", "toString.valueOf"},
		},
		// The cases every SDK checks its output against.
		{
			name:         "parity: several capabilities",
			capabilities: `{"sampling": {"tools": {}, "context": {}}, "roots": {"listChanged": true}, "extensions": {"io.modelcontextprotocol/ui": {"mimeTypes": ["x"]}}, "experimental": {"a": {"b": {"c": {}}}}}`,
			want:         []string{"experimental", "experimental.a", "extensions", "extensions.io.modelcontextprotocol/ui", "roots", "sampling", "sampling.context", "sampling.tools"},
		},
		{name: "parity: empty keys and non-objects", capabilities: `{"": {}, "a": {"": {}}, "b": [], "c": null, "d": 1}`, want: []string{"a"}},
		{
			name:         "parity: code point order past the BMP",
			capabilities: `{"𝒳": {"z": {}}, "￿": {}, "z": {}}`,
			want:         []string{"z", "￿", "\U0001d4b3", "\U0001d4b3.z"},
		},
		{
			name:         "astral characters are counted and ordered by code point",
			capabilities: `{"` + strings.Repeat("😀", 128) + `": {}, "` + strings.Repeat("😀", 129) + `": {}, "～": {}, "😀": {"～": {}}}`,
			want:         []string{"～", "😀", "😀.～", strings.Repeat("😀", 128)},
		},
		{
			name:         "a child token's length counts the key in code points",
			capabilities: `{"😀": {"` + strings.Repeat("a", 126) + `": {}, "` + strings.Repeat("a", 127) + `": {}}}`,
			want:         []string{"😀", "😀." + strings.Repeat("a", 126)},
		},
		{
			name:         "a child token is counted in code points, not bytes",
			capabilities: `{"a": {"` + strings.Repeat("é", 126) + `": {}, "` + strings.Repeat("é", 127) + `": {}}}`,
			want:         []string{"a", "a." + strings.Repeat("é", 126)},
		},
		{
			// encoding/json, like go-sdk's and mcp-go's decoders, reads a lone
			// surrogate or an invalid byte as U+FFFD.
			name:         "a lone surrogate is the replacement character",
			capabilities: `{"\ud800": {}, "a\udfffb": {"😀": {}}}`,
			want:         []string{"a�b", "a�b.😀", "�"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := clientCapabilityTokens(capabilitiesMeta(t, test.capabilities))
			require.NotNil(t, got)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestClientCapabilityTokensNeedAnObject(t *testing.T) {
	for _, value := range []string{`null`, `[]`, `[{}]`, `"sampling"`, `1`, `true`} {
		assert.Nil(t, clientCapabilityTokens(capabilitiesMeta(t, value)), value)
	}
	assert.Nil(t, clientCapabilityTokens(nil))
	assert.Nil(t, clientCapabilityTokens(map[string]any{}))
	assert.Nil(t, clientCapabilityTokens(map[string]any{"clientCapabilities": map[string]any{"sampling": map[string]any{}}}))
}

func TestClientCapabilityTokensLeaveOutLongTokensThenSortAndCap(t *testing.T) {
	capabilities := map[string]any{}
	for i := range 40 {
		capabilities[fmt.Sprintf("k%02d", i)] = map[string]any{}
	}
	capabilities[strings.Repeat("a", 128)] = map[string]any{"b": map[string]any{}} // "a…a.b" is 130 code points
	capabilities[strings.Repeat("é", 128)] = map[string]any{}                      // 128 code points, 256 bytes
	capabilities["Z"] = map[string]any{}

	tokens := clientCapabilityTokens(map[string]any{clientCapabilitiesMetaKey: capabilities})

	require.Len(t, tokens, 32)
	assert.True(t, slices.IsSorted(tokens))
	assert.Equal(t, []string{"Z", strings.Repeat("a", 128)}, tokens[:2])
	assert.NotContains(t, tokens, strings.Repeat("a", 128)+".b")
	assert.Equal(t, "k29", tokens[31])
	assert.Equal(t, []string{strings.Repeat("é", 128)},
		clientCapabilityTokens(map[string]any{clientCapabilitiesMetaKey: map[string]any{strings.Repeat("é", 128): map[string]any{}}}))
	assert.Equal(t, []string{},
		clientCapabilityTokens(map[string]any{clientCapabilitiesMetaKey: map[string]any{strings.Repeat("é", 129): map[string]any{}}}))
}

// The first 32 are the first 32 of every token, sorted by code point.
func TestClientCapabilityTokensKeepTheFirst32(t *testing.T) {
	random := rand.New(rand.NewSource(42))
	alphabet := []string{"a", "b", "Z", ".", "é", "～", "😀", "￿", ""}
	name := func() string {
		var b strings.Builder
		for range 1 + random.Intn(4) {
			b.WriteString(alphabet[random.Intn(len(alphabet))])
		}
		return b.String()
	}
	byCodePoint := func(a, b string) int { return slices.Compare([]rune(a), []rune(b)) }
	for range 200 {
		capabilities := map[string]any{}
		for range random.Intn(60) {
			children := map[string]any{}
			for range random.Intn(6) {
				if random.Intn(3) == 0 {
					children[name()] = true
				} else {
					children[name()] = map[string]any{}
				}
			}
			capabilities[name()] = children
		}
		every := map[string]bool{}
		for key, value := range capabilities {
			children := value.(map[string]any)
			if key == "" {
				continue
			}
			if key == "elicitation" && len(children) == 0 {
				every["elicitation.form"] = true
			}
			every[key] = true
			for child, value := range children {
				if _, object := value.(map[string]any); object && child != "" {
					every[key+"."+child] = true
				}
			}
		}
		want := make([]string, 0, len(every))
		for token := range every {
			want = append(want, token)
		}
		slices.SortFunc(want, byCodePoint)
		want = want[:min(len(want), 32)]

		assert.Equal(t, want, clientCapabilityTokens(map[string]any{clientCapabilitiesMetaKey: capabilities}))
	}
}

func TestClientCapabilityTokensBuildNoTokenForAKeyTooLong(t *testing.T) {
	children := map[string]any{}
	for i := range 4096 {
		children[fmt.Sprintf("c%d", i)] = map[string]any{}
	}
	meta := map[string]any{clientCapabilitiesMetaKey: map[string]any{strings.Repeat("k", 16384): children, "roots": map[string]any{}}}

	allocated := testing.AllocsPerRun(5, func() { clientCapabilityTokens(meta) })

	assert.Equal(t, []string{"roots"}, clientCapabilityTokens(meta))
	// Building each child token would allocate 4096 strings of 16 KiB.
	assert.Less(t, allocated, 100.0)
}

// A key just short enough to be a token, with many children, builds only the
// tokens it keeps, so the work does not grow with the key's length.
func TestClientCapabilityTokensBuildOnlyTheTokensKept(t *testing.T) {
	children := map[string]any{}
	for i := range 4096 {
		children[fmt.Sprintf("c%d", i)] = map[string]any{}
	}
	key := strings.Repeat("😀", 120)
	meta := map[string]any{clientCapabilitiesMetaKey: map[string]any{key: children}}

	allocated := testing.AllocsPerRun(5, func() { clientCapabilityTokens(meta) })

	tokens := clientCapabilityTokens(meta)
	require.Len(t, tokens, 32)
	assert.Equal(t, key, tokens[0])
	assert.Equal(t, key+".c0", tokens[1])
	// Building every child token would allocate 4096 strings of about 490 bytes.
	assert.Less(t, allocated, 1000.0)
}

// The 32 tokens kept hold nothing of the tokens left out.
func TestClientCapabilityTokensRetainOnlyTheTokensKept(t *testing.T) {
	children := map[string]any{}
	for i := range 100_000 {
		children[fmt.Sprintf("c%d", i)] = map[string]any{}
	}
	meta := map[string]any{clientCapabilitiesMetaKey: map[string]any{"k": children}}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	tokens := clientCapabilityTokens(meta)
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(meta)

	require.Len(t, tokens, 32)
	// Keeping every token alive would hold about 100,000 strings, over 2 MB.
	assert.Less(t, int64(after.HeapAlloc)-int64(before.HeapAlloc), int64(512<<10))
	runtime.KeepAlive(tokens)
}

func TestCaptureToolCallClientCapabilities(t *testing.T) {
	for _, test := range []struct {
		name string
		meta map[string]any
		want any
	}{
		{name: "declared", meta: capabilitiesMeta(t, `{"sampling": {}, "elicitation": {}}`), want: []any{"elicitation", "elicitation.form", "sampling"}},
		{name: "declared none is sent as []", meta: capabilitiesMeta(t, `{}`), want: []any{}},
		{name: "without the key", meta: map[string]any{"progressToken": 1}},
		{name: "without _meta"},
		{name: "not an object", meta: capabilitiesMeta(t, `null`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "search_docs", RequestMeta: test.meta}))
			require.Len(t, client.messages, 1)
			assertSerializedProperty(t, client.messages[0], propertyClientCapabilities, test.want)
		})
	}
}

func TestClientCapabilitiesAreNotOnTheException(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:    "explode",
		Error:       errors.New("boom"),
		RequestMeta: capabilitiesMeta(t, `{"sampling": {}}`),
		Properties:  posthog.Properties{"plan": "pro"},
	}))

	require.Len(t, client.messages, 2)
	assertSerializedProperty(t, client.messages[0], propertyClientCapabilities, []any{"sampling"})
	exception := requireException(t, client.messages[1])
	assertSerializedProperty(t, exception, propertyClientCapabilities, nil)
	assertSerializedProperty(t, exception, "plan", "pro")
}

// Neither the call's properties nor the request context's set the property,
// on any event.
func TestHostPropertiesCannotSetClientCapabilities(t *testing.T) {
	forged := posthog.Properties{propertyClientCapabilities: []string{"forged"}}
	ctx := posthog.WithRequestContext(context.Background(), posthog.RequestContext{Properties: forged})
	for _, meta := range []map[string]any{nil, capabilitiesMeta(t, `{"roots": {}}`)} {
		var want any
		if meta != nil {
			want = []any{"roots"}
		}
		client := &fakeEnqueueClient{}
		analytics := New(client)
		event := EventContext{RequestMeta: meta, Properties: forged}
		require.NoError(t, analytics.CaptureToolCall(ctx, ToolCall{ToolName: "explode", Error: errors.New("boom"), RequestMeta: meta, Properties: forged}))
		require.NoError(t, analytics.CaptureUnknownTool(ctx, UnknownTool{EventContext: event, ToolName: "nope"}))
		require.NoError(t, analytics.CaptureInputRequired(ctx, InputRequired{EventContext: event, ToolName: "deploy"}))
		require.NoError(t, analytics.CaptureMissingCapability(ctx, MissingCapability{EventContext: event, ToolName: "missing"}))

		require.Len(t, client.messages, 5)
		for _, message := range client.messages {
			if _, ok := message.(posthog.Exception); ok {
				assertSerializedProperty(t, message, propertyClientCapabilities, nil)
				continue
			}
			assertSerializedProperty(t, message, propertyClientCapabilities, want)
		}
	}
}

func TestEveryManualCaptureRecordsClientCapabilities(t *testing.T) {
	meta := capabilitiesMeta(t, `{"elicitation": {"form": {}}}`)
	want := []any{"elicitation", "elicitation.form"}
	event := EventContext{RequestMeta: meta}
	for name, capture := range map[string]func(*Analytics) error{
		"$mcp_tool_call": func(a *Analytics) error {
			return a.CaptureToolCall(context.Background(), ToolCall{ToolName: "search_docs", RequestMeta: meta})
		},
		"$mcp_unknown_tool": func(a *Analytics) error {
			return a.CaptureUnknownTool(context.Background(), UnknownTool{EventContext: event, ToolName: "nope"})
		},
		"$mcp_input_required": func(a *Analytics) error {
			return a.CaptureInputRequired(context.Background(), InputRequired{EventContext: event, ToolName: "deploy"})
		},
		"$mcp_missing_capability": func(a *Analytics) error {
			return a.CaptureMissingCapability(context.Background(), MissingCapability{EventContext: event, ToolName: "missing"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			captured := captureOptional(t, capture)
			assert.Equal(t, name, captured.Event)
			assertSerializedProperty(t, captured, propertyClientCapabilities, want)
		})
	}
}

// longTokensMeta declares 32 tokens of 128 three-byte characters, about 12 KB.
func longTokensMeta() (map[string]any, []any) {
	capabilities := map[string]any{}
	want := make([]any, 0, 32)
	for i := range 32 {
		token := fmt.Sprintf("%c", 'a'+i) + strings.Repeat("€", 127)
		capabilities[token] = map[string]any{}
		want = append(want, token)
	}
	return map[string]any{clientCapabilitiesMetaKey: capabilities}, want
}

// The property is kept whole while the event fits and dropped whole after
// everything else optional, $set included, never shortened.
func TestClientCapabilitiesAreDroppedWholeUnderTheSizeBound(t *testing.T) {
	meta, tokens := longTokensMeta()
	for _, test := range []struct {
		name string
		// required fills the event with what no stage drops.
		required int
		want     any
	}{
		{name: "fits", required: 60_000, want: tokens},
		{name: "does not fit", required: 95_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			distinctID := strings.Repeat("d", test.required)
			custom := posthog.Properties{"blob": strings.Repeat("x", 30_000)}
			set := posthog.Properties{"bio": strings.Repeat("s", 30_000)}
			event := EventContext{DistinctID: distinctID, RequestMeta: meta, Properties: custom, SetProperties: set}
			for name, capture := range map[string]func(*Analytics) error{
				"$mcp_tool_call": func(a *Analytics) error {
					return a.CaptureToolCall(context.Background(), ToolCall{
						ToolName: "export", DistinctID: distinctID, RequestMeta: meta, Properties: custom, SetProperties: set,
						Response: map[string]any{"text": strings.Repeat("r", 50_000)},
					})
				},
				"$mcp_unknown_tool": func(a *Analytics) error {
					return a.CaptureUnknownTool(context.Background(), UnknownTool{EventContext: event, ToolName: "nope"})
				},
				"$mcp_input_required": func(a *Analytics) error {
					return a.CaptureInputRequired(context.Background(), InputRequired{EventContext: event, ToolName: "deploy",
						Parameters: map[string]any{"text": strings.Repeat("p", 50_000)}})
				},
				"$mcp_missing_capability": func(a *Analytics) error {
					return a.CaptureMissingCapability(context.Background(), MissingCapability{EventContext: event, ToolName: "missing"})
				},
			} {
				t.Run(name, func(t *testing.T) {
					captured := captureOptional(t, capture)
					assert.LessOrEqual(t, capturedSize(t, captured), maxEventBytes)
					assert.NotContains(t, captured.Properties, "blob")
					assert.NotContains(t, captured.Properties, "$set")
					assertSerializedProperty(t, captured, propertyClientCapabilities, test.want)
				})
			}
		})
	}
}

// Requests on one recorder, sequential or concurrent, never share their
// declarations.
func TestClientCapabilitiesStayWithTheirRequest(t *testing.T) {
	queue := &lockedQueue{}
	analytics := New(queue)
	const calls = 64
	done := make(chan error, calls)
	for i := range calls {
		go func() {
			call := ToolCall{ToolName: "search_docs", SessionID: fmt.Sprintf("ses_%d", i)}
			if i%2 == 0 {
				call.RequestMeta = map[string]any{clientCapabilitiesMetaKey: map[string]any{fmt.Sprintf("c%d", i): map[string]any{}}}
			}
			done <- analytics.CaptureToolCall(context.Background(), call)
		}()
	}
	for range calls {
		require.NoError(t, <-done)
	}
	require.Len(t, queue.messages, calls)
	for _, message := range queue.messages {
		capture := requireCapture(t, message)
		var i int
		_, err := fmt.Sscanf(capture.Properties[propertySessionID].(string), "ses_%d", &i)
		require.NoError(t, err)
		if i%2 == 0 {
			assert.Equal(t, []string{fmt.Sprintf("c%d", i)}, capture.Properties[propertyClientCapabilities])
		} else {
			assert.NotContains(t, capture.Properties, propertyClientCapabilities)
		}
	}
}

func capturedSize(t *testing.T, capture posthog.Capture) int {
	t.Helper()
	size, err := messageSize(capture)
	require.NoError(t, err)
	return size
}

type lockedQueue struct {
	mu       sync.Mutex
	messages []posthog.Message
}

func (q *lockedQueue) Enqueue(message posthog.Message) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.messages = append(q.messages, message)
	return nil
}

// Every stage table drops the property only in its last stage, so a new table
// cannot lose an event that would fit without it, or drop it before the host's
// own optional properties.
func TestOnlyTheLastStageDropsClientCapabilities(t *testing.T) {
	toolCall := make([]bool, len(captureStages))
	for i, stage := range captureStages {
		toolCall[i] = stage.dropCapabilities
	}
	for name, drops := range map[string][]bool{
		"$mcp_tool_call":      toolCall,
		"optional events":     optionalDrops(optionalStages),
		"$mcp_input_required": optionalDrops(inputRequiredStages),
	} {
		t.Run(name, func(t *testing.T) {
			require.NotEmpty(t, drops)
			for i, drop := range drops {
				assert.Equal(t, i == len(drops)-1, drop, "stage %d", i)
			}
		})
	}
}

func optionalDrops(stages []optionalStage) []bool {
	drops := make([]bool, len(stages))
	for i, stage := range stages {
		drops[i] = stage.dropCapabilities
	}
	return drops
}
