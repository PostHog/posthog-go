package posthogmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
	testerrors "github.com/posthog/posthog-go/v2/posthogmcp/testdata/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEnqueueClient struct {
	messages []posthog.Message
	errors   []error
}

func (f *fakeEnqueueClient) Enqueue(message posthog.Message) error {
	f.messages = append(f.messages, message)
	index := len(f.messages) - 1
	if index < len(f.errors) {
		return f.errors[index]
	}
	return nil
}

func TestCaptureToolCallMinimal(t *testing.T) {
	client := &fakeEnqueueClient{}
	analytics := New(client)

	require.NoError(t, analytics.CaptureToolCall(context.Background(), ToolCall{ToolName: "search_docs"}))
	require.Len(t, client.messages, 1)

	capture := requireCapture(t, client.messages[0])
	assertDistinctID(t, minted, capture.DistinctId)
	assert.Equal(t, eventToolCall, capture.Event)
	assert.Equal(t, analyticsSource, capture.Properties[propertySource])
	assert.Equal(t, "search_docs", capture.Properties[propertyResourceName])
	assert.Equal(t, "search_docs", capture.Properties[propertyToolName])
	assert.Equal(t, float64(0), capture.Properties[propertyDurationMS])
	assert.Equal(t, false, capture.Properties[propertyIsError])
	assertPersonProfileOption(t, capture, false)
	assert.Equal(t, capture.DistinctId, capture.Properties[propertySessionID])
	assert.NotContains(t, capture.Properties, propertySet)
	assert.Nil(t, capture.Groups)
}

func TestCaptureToolCallCompleteMappingAndPrecedence(t *testing.T) {
	client := &fakeEnqueueClient{}
	analytics := New(client)
	parameters := map[string]any{"query": "select 1"}
	response := map[string]any{"rows": []any{1, 2}}
	groups := posthog.Groups{"organization": "org_1"}
	setProperties := posthog.Properties{"plan": "pro"}
	custom := posthog.Properties{
		propertyClientName:     "custom-client",
		propertyGroups:         map[string]any{"organization": "wrong"},
		propertySet:            map[string]any{"plan": "wrong"},
		propertyProcessProfile: false,
		propertySessionID:      "wrong-session",
		"environment":          "test",
	}

	require.NoError(t, analytics.CaptureToolCall(context.Background(), ToolCall{
		ToolName:        "query",
		ToolDescription: "Run a query",
		ToolCategory:    "Data",
		DistinctID:      "user_1",
		SessionID:       "session_1",
		Groups:          groups,
		SetProperties:   setProperties,
		ServerName:      "server",
		ServerVersion:   "1.0",
		ClientName:      "client",
		ClientVersion:   "2.0",
		ProtocolVersion: "2026-07-28",
		Intent:          "  inspect data  ",
		Parameters:      parameters,
		Response:        response,
		Duration:        1500 * time.Microsecond,
		Properties:      custom,
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "user_1", capture.DistinctId)
	assert.Equal(t, float64(1.5), capture.Properties[propertyDurationMS])
	assert.Equal(t, "client", capture.Properties[propertyClientName])
	assert.Equal(t, "session_1", capture.Properties[propertySessionID])
	assert.Equal(t, "inspect data", capture.Properties[propertyIntent])
	assert.Equal(t, string(IntentSourceContextParameter), capture.Properties[propertyIntentSource])
	assert.Equal(t, posthog.Groups{"organization": "org_1"}, capture.Groups)
	assert.Equal(t, posthog.Groups{"organization": "org_1"}, capture.Properties[propertyGroups])
	assert.Equal(t, posthog.Properties{"plan": "pro"}, capture.Properties[propertySet])
	assertPersonProfileOption(t, capture, false)
	assert.Equal(t, "test", capture.Properties["environment"])

	assert.Equal(t, map[string]any{"query": "select 1"}, parameters)
	assert.Equal(t, map[string]any{"rows": []any{1, 2}}, response)
	assert.Equal(t, posthog.Groups{"organization": "org_1"}, groups)
	assert.Equal(t, posthog.Properties{"plan": "pro"}, setProperties)
	assert.Equal(t, false, custom[propertyProcessProfile])
}

func TestCaptureToolCallPersonProfileSerializedPayloads(t *testing.T) {
	for _, test := range []struct {
		name           string
		distinctID     string
		flag           any
		options        posthog.Options
		contextOptions posthog.Options
		want           any
	}{
		{
			name:       "identified explicit opt-out",
			distinctID: "user_1",
			flag:       false,
			want:       false,
		},
		{
			name:       "identified omits explicit true",
			distinctID: "user_1",
			flag:       true,
			want:       nil,
		},
		{
			name: "anonymous cannot opt in",
			flag: true,
			want: false,
		},
		{
			name:       "identified option opt-out",
			distinctID: "user_1",
			options:    posthog.Options{optionProcessProfile: false},
			want:       false,
		},
		{
			name:       "option wins over legacy opt-out",
			distinctID: "user_1",
			flag:       false,
			options:    posthog.Options{optionProcessProfile: true},
			want:       true,
		},
		{
			name:    "anonymous option cannot opt in",
			options: posthog.Options{optionProcessProfile: true},
			want:    false,
		},
		{
			name:           "request-context option applies",
			distinctID:     "user_1",
			contextOptions: posthog.Options{optionProcessProfile: false},
			want:           false,
		},
		{
			name:           "call option wins over request-context option",
			distinctID:     "user_1",
			options:        posthog.Options{optionProcessProfile: true},
			contextOptions: posthog.Options{optionProcessProfile: false},
			want:           true,
		},
		{
			name:       "typed-nil option keeps legacy opt-out",
			distinctID: "user_1",
			flag:       false,
			options:    posthog.Options{optionProcessProfile: (*bool)(nil)},
			want:       false,
		},
		{
			name:           "nil call option keeps request-context option",
			distinctID:     "user_1",
			options:        posthog.Options{optionProcessProfile: nil},
			contextOptions: posthog.Options{optionProcessProfile: false},
			want:           false,
		},
		{
			name:           "typed-nil call option keeps request-context option",
			distinctID:     "user_1",
			options:        posthog.Options{optionProcessProfile: (*bool)(nil)},
			contextOptions: posthog.Options{optionProcessProfile: false},
			want:           false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.contextOptions != nil {
				ctx = posthog.WithRequestContext(ctx, posthog.RequestContext{Options: test.contextOptions})
			}
			options := posthog.Options{"product_tour_id": "tour_1"}
			for name, value := range test.options {
				options[name] = value
			}
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(ctx, ToolCall{
				ToolName:     "query",
				DistinctID:   test.distinctID,
				IsError:      true,
				Error:        errors.New("request failed"),
				Properties:   posthog.Properties{propertyProcessProfile: test.flag},
				EventOptions: options,
			}))
			require.Len(t, client.messages, 2)

			assertPersonProfileOption(t, client.messages[0], test.want)
			assertPersonProfileOption(t, client.messages[1], test.want)
			assert.Equal(t, "tour_1", client.messages[0].(posthog.Capture).Options["product_tour_id"])
			assert.Equal(t, "tour_1", client.messages[1].(posthog.Exception).Options["product_tour_id"])
			if test.options != nil {
				assert.Equal(t, test.options[optionProcessProfile], options[optionProcessProfile], "caller's Options must not be modified")
			}
		})
	}
}

func TestCaptureToolCallPersonProfileOptOutSurvivesClientDefaults(t *testing.T) {
	payloads := make(chan []byte, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read capture request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		payloads <- body
		var request struct {
			Batch []struct {
				UUID string `json:"uuid"`
			} `json:"batch"`
		}
		results := map[string]any{}
		if json.Unmarshal(body, &request) == nil {
			for _, event := range request.Batch {
				results[event.UUID] = map[string]string{"result": "ok"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

	client, err := posthog.NewWithConfig("test-key", posthog.Config{
		Endpoint:  server.URL,
		BatchSize: 1,
		DefaultEventProperties: posthog.Properties{
			propertyProcessProfile: true,
			"service":              "api",
		},
	})
	require.NoError(t, err)
	defer client.Close()

	for _, test := range []struct {
		name string
		call ToolCall
		want bool
	}{
		{name: "identified opt-out", call: ToolCall{ToolName: "query", DistinctID: "user_1", Properties: posthog.Properties{propertyProcessProfile: false}}, want: false},
		{name: "anonymous opt-out", call: ToolCall{ToolName: "query"}, want: false},
		{name: "identified default", call: ToolCall{ToolName: "query", DistinctID: "user_2"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, New(client).CaptureToolCall(context.Background(), test.call))
			select {
			case body := <-payloads:
				var payload struct {
					Batch []struct {
						Properties map[string]any `json:"properties"`
						Options    map[string]any `json:"options"`
					} `json:"batch"`
				}
				require.NoError(t, json.Unmarshal(body, &payload))
				require.Len(t, payload.Batch, 1)
				event := payload.Batch[0]
				assert.Equal(t, test.want, event.Options["process_person_profile"])
				assert.NotContains(t, event.Properties, propertyProcessProfile)
				assert.Equal(t, "api", event.Properties["service"])
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for capture request")
			}
		})
	}
}

func TestCaptureToolCallSessionFallbackAndAnonymousSetSuppression(t *testing.T) {
	for _, test := range []struct {
		name       string
		call       ToolCall
		distinctID string
		personless bool
	}{
		{
			name:       "session fallback",
			call:       ToolCall{ToolName: "tool", SessionID: "session_1", SetProperties: posthog.Properties{"email": "ignored"}},
			distinctID: "session_1",
			personless: true,
		},
		{
			name:       "minted session fallback",
			call:       ToolCall{ToolName: "tool", SetProperties: posthog.Properties{"email": "ignored"}},
			distinctID: minted,
			personless: true,
		},
		{
			name:       "explicit identity",
			call:       ToolCall{ToolName: "tool", DistinctID: "user_1"},
			distinctID: "user_1",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), test.call))
			capture := requireCapture(t, client.messages[0])
			assertDistinctID(t, test.distinctID, capture.DistinctId)
			assert.NotContains(t, capture.Properties, propertySet)
			if test.personless {
				assertPersonProfileOption(t, capture, false)
			} else {
				assertPersonProfileOption(t, capture, nil)
			}
		})
	}
}

func TestCaptureToolCallValidation(t *testing.T) {
	for _, test := range []struct {
		name string
		call ToolCall
		want string
	}{
		{name: "empty name", call: ToolCall{}, want: "ToolName"},
		{name: "blank name", call: ToolCall{ToolName: "  \t"}, want: "ToolName"},
		{name: "negative duration", call: ToolCall{ToolName: "tool", Duration: -1}, want: "Duration"},
		{name: "invalid intent source", call: ToolCall{ToolName: "tool", IntentSource: "model"}, want: "IntentSource"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			err := New(client).CaptureToolCall(context.Background(), test.call)
			require.ErrorContains(t, err, test.want)
			assert.Empty(t, client.messages)
		})
	}

	require.ErrorContains(t, (*Analytics)(nil).CaptureToolCall(context.Background(), ToolCall{ToolName: "tool"}), "nil enqueue client")
	require.ErrorContains(t, New(nil).CaptureToolCall(context.Background(), ToolCall{ToolName: "tool"}), "nil enqueue client")
}

type panickingError struct{}

func (panickingError) Error() string { panic("should not run") }

func TestCaptureToolCallFailureAndException(t *testing.T) {
	client := &fakeEnqueueClient{}
	token := "phc_abcdefghijklmnopqrstuvwxyz"
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		DistinctID: "user_1",
		Groups:     posthog.Groups{"organization": "org_1"},
		IsError:    true,
		Error:      errors.New("request failed with " + token),
		ErrorType:  "validation",
	}))
	require.Len(t, client.messages, 2)

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, true, capture.Properties[propertyIsError])
	assert.Equal(t, "validation", capture.Properties[propertyErrorType])
	assert.Equal(t, "request failed with [redacted]", capture.Properties[propertyErrorMessage])

	exception := requireException(t, client.messages[1])
	require.Len(t, exception.ExceptionList, 1)
	item := exception.ExceptionList[0]
	assert.Equal(t, "Error", item.Type)
	assert.Equal(t, "request failed with [redacted]", item.Value)
	require.NotNil(t, item.Mechanism)
	assert.Equal(t, true, *item.Mechanism.Handled)
	assert.Equal(t, true, *item.Mechanism.Synthetic)
	assert.Nil(t, item.Stacktrace)
	assert.Equal(t, "mcp.tool_call", exception.Properties[propertyExceptionSource])
	assert.Equal(t, posthog.Groups{"organization": "org_1"}, exception.Properties[propertyGroups])
}

func TestCaptureToolCallFailureDefaultsAndDisableFanout(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client, WithExceptionAutocapture(false)).CaptureToolCall(context.Background(), ToolCall{
		ToolName: "query",
		IsError:  true,
	}))
	require.Len(t, client.messages, 1)
	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "Error", capture.Properties[propertyErrorType])
	assert.Equal(t, "Tool query returned an error", capture.Properties[propertyErrorMessage])

}

func TestCaptureToolCallErrorSignals(t *testing.T) {
	tests := []struct {
		name          string
		call          ToolCall
		wantIsError   bool
		wantException bool
	}{
		{name: "success", call: ToolCall{ToolName: "query"}},
		{name: "IsError without Error", call: ToolCall{ToolName: "query", IsError: true}, wantIsError: true},
		{name: "Error without IsError", call: ToolCall{ToolName: "query", Error: errors.New("boom")}, wantIsError: true, wantException: true},
		{name: "IsError and Error", call: ToolCall{ToolName: "query", IsError: true, Error: errors.New("boom")}, wantIsError: true, wantException: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), tt.call))

			capture := requireCapture(t, client.messages[0])
			assert.Equal(t, tt.wantIsError, capture.Properties[propertyIsError])
			if tt.wantException {
				require.Len(t, client.messages, 2)
				assert.Equal(t, "boom", requireException(t, client.messages[1]).ExceptionList[0].Value)
			} else {
				assert.Len(t, client.messages, 1)
			}
		})
	}
}

func TestCaptureToolCallPanickingErrorFailsWithoutEnqueue(t *testing.T) {
	client := &fakeEnqueueClient{}
	err := New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", IsError: true, Error: panickingError{}})
	require.ErrorContains(t, err, "Error method panicked")
	assert.Empty(t, client.messages)
}

func TestCaptureToolCallEmptyErrorUsesFallbackMessage(t *testing.T) {
	for _, message := range []string{"", "   "} {
		client := &fakeEnqueueClient{}
		require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
			ToolName: "query",
			IsError:  true,
			Error:    errors.New(message),
		}))
		require.Len(t, client.messages, 2)
		capture := requireCapture(t, client.messages[0])
		assert.Equal(t, "Tool query returned an error", capture.Properties[propertyErrorMessage])
		exception := requireException(t, client.messages[1])
		assert.Equal(t, "Tool query returned an error", exception.ExceptionList[0].Value)
		assert.NoError(t, exception.Validate())
	}
}

func TestCaptureToolCallAttemptsAllEnqueues(t *testing.T) {
	client := &fakeEnqueueClient{errors: []error{errors.New("capture full"), errors.New("exception full")}}
	err := New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", Error: errors.New("boom")})
	require.Error(t, err)
	assert.ErrorContains(t, err, "enqueue $mcp_tool_call: capture full")
	assert.ErrorContains(t, err, "enqueue $exception: exception full")
	assert.Len(t, client.messages, 2)
}

func TestCaptureToolCallKeepsEventsWithUnencodableValues(t *testing.T) {
	selfMap := map[string]any{"name": "loop"}
	selfMap["self"] = selfMap
	selfSlice := []any{"loop", nil}
	selfSlice[1] = selfSlice
	type reading struct{ Value float64 }

	for _, test := range []struct {
		name  string
		value any
		want  any
	}{
		{
			name:  "NaN and infinities",
			value: map[string]any{"nan": math.NaN(), "high": math.Inf(1), "ok": 1.5},
			want:  map[string]any{"nan": "[Unserializable: float64]", "high": "[Unserializable: float64]", "ok": json.Number("1.5")},
		},
		{
			name:  "nested map keeps encodable siblings",
			value: map[string]any{"filters": map[string]any{"limit": 10, "callback": func() {}}},
			want:  map[string]any{"filters": map[string]any{"limit": json.Number("10"), "callback": "[Unserializable: func()]"}},
		},
		{
			name:  "self-referential map",
			value: selfMap,
			want:  map[string]any{"name": "loop", "self": "[Circular ~]"},
		},
		{
			name:  "slice keeps encodable elements",
			value: map[string]any{"values": []any{1, "keep", math.NaN()}},
			want:  map[string]any{"values": []any{json.Number("1"), "keep", "[Unserializable: float64]"}},
		},
		{
			name:  "self-referential slice",
			value: selfSlice,
			want:  []any{"loop", "[Circular ~]"},
		},
		{
			name:  "struct with NaN field",
			value: reading{Value: math.NaN()},
			want:  "[Unserializable: posthogmcp.reading]",
		},
		{
			name:  "channel and panicking marshaler",
			value: map[string]any{"events": make(chan int), "value": panickingJSON{}},
			want:  map[string]any{"events": "[Unserializable: chan int]", "value": "[Unserializable: posthogmcp.panickingJSON]"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client, WithExceptionAutocapture(false)).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "query",
				Parameters: test.value,
				Response:   test.value,
				Properties: posthog.Properties{"payload": test.value},
			}))
			require.Len(t, client.messages, 1)
			capture := requireCapture(t, client.messages[0])
			assert.Equal(t, test.want, capture.Properties[propertyParameters])
			assert.Equal(t, test.want, capture.Properties[propertyResponse])
			assert.Equal(t, test.want, capture.Properties["payload"])
		})
	}
}

type panickingJSON struct{}

func (panickingJSON) MarshalJSON() ([]byte, error) { panic("secret payload") }

func TestCaptureToolCallWireGolden(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client, WithExceptionAutocapture(false)).CaptureToolCall(context.Background(), ToolCall{
		ToolName:        "search_docs",
		ToolDescription: "Search documentation",
		ToolCategory:    "Docs",
		DistinctID:      "user_1",
		SessionID:       "session_1",
		Groups:          posthog.Groups{"organization": "org_1"},
		SetProperties:   posthog.Properties{"plan": "pro"},
		ServerName:      "docs-server",
		ServerVersion:   "1.0.0",
		ClientName:      "test-client",
		ClientVersion:   "2.0.0",
		ProtocolVersion: "2026-07-28",
		Intent:          "Find setup instructions",
		IntentSource:    IntentSourceInferred,
		Parameters:      map[string]any{"query": "setup"},
		Response:        map[string]any{"content": []any{map[string]any{"type": "text", "text": "Found"}}},
		Duration:        42 * time.Millisecond,
		Properties:      posthog.Properties{"environment": "test"},
		Timestamp:       time.Date(2026, 8, 2, 1, 2, 3, 0, time.UTC),
	}))

	actual := normalizedCaptureWire(t, requireCapture(t, client.messages[0]))
	expected, err := os.ReadFile("testdata/tool_call.golden.json")
	require.NoError(t, err)
	assert.JSONEq(t, string(expected), string(actual))
}

func TestOptionalEventNilOptionKeepsRequestContextOption(t *testing.T) {
	ctx := posthog.WithFreshRequestContext(context.Background(), posthog.RequestContext{
		Options: posthog.Options{"cookieless_mode": true},
	})
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureUnknownTool(ctx, UnknownTool{
		EventContext: EventContext{DistinctID: "user_1", EventOptions: posthog.Options{"cookieless_mode": nil}},
		ToolName:     "nope",
	}))
	require.Len(t, client.messages, 1)
	assert.Equal(t, true, requireCapture(t, client.messages[0]).Options["cookieless_mode"])
}

// assertPersonProfileOption checks the process_person_profile option, which
// is absent when want is nil, and that the legacy property is never set.
func assertPersonProfileOption(t *testing.T, message posthog.Message, want any) {
	t.Helper()
	var options posthog.Options
	var properties posthog.Properties
	switch m := message.(type) {
	case posthog.Capture:
		options, properties = m.Options, m.Properties
	case posthog.Exception:
		options, properties = m.Options, m.Properties
	default:
		t.Fatalf("unexpected message type %T", message)
	}
	assert.NotContains(t, properties, propertyProcessProfile)
	if want == nil {
		assert.NotContains(t, options, optionProcessProfile)
		return
	}
	assert.Equal(t, want, options[optionProcessProfile])
}

func assertSerializedProperty(t *testing.T, message posthog.Message, key string, want any) {
	t.Helper()
	data, err := json.Marshal(message.APIfy())
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload))
	properties, ok := payload["properties"].(map[string]any)
	require.True(t, ok, "properties type = %T", payload["properties"])
	if want == nil {
		assert.NotContains(t, properties, key)
		return
	}
	assert.Equal(t, want, properties[key])
}

func normalizedCaptureWire(t *testing.T, capture posthog.Capture) []byte {
	t.Helper()
	data, err := json.Marshal(capture.APIfy())
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(data, &wire))
	delete(wire, "uuid")
	delete(wire, "timestamp")
	properties := wire["properties"].(map[string]any)
	for _, key := range []string{"$lib", "$lib_version", "$go_version", "$os", "$os_version", "$os_distro", "$is_server"} {
		delete(properties, key)
	}
	result, err := json.MarshalIndent(wire, "", "  ")
	require.NoError(t, err)
	return result
}

func requireCapture(t *testing.T, message posthog.Message) posthog.Capture {
	t.Helper()
	capture, ok := message.(posthog.Capture)
	require.True(t, ok, "message type = %T", message)
	return capture
}

// minted stands for the "ses_<UUIDv7>" a call without any session gets.
const minted = "<minted>"

var mintedSessionPattern = regexp.MustCompile(`^ses_[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func assertDistinctID(t *testing.T, want, got string) {
	t.Helper()
	if want == minted {
		assert.Regexp(t, mintedSessionPattern, got)
		return
	}
	assert.Equal(t, want, got)
}

func requireException(t *testing.T, message posthog.Message) posthog.Exception {
	t.Helper()
	exception, ok := message.(posthog.Exception)
	require.True(t, ok, "message type = %T", message)
	return exception
}

func TestCaptureToolCallDistinctIDFromRequestContext(t *testing.T) {
	requestCtx := posthog.WithRequestContext(context.Background(), posthog.RequestContext{DistinctId: "request_user"})
	tests := []struct {
		name           string
		ctx            context.Context
		distinctID     string
		wantDistinctID string
	}{
		{name: "request context fills missing ID", ctx: requestCtx, wantDistinctID: "request_user"},
		{name: "request session ID stands in for a missing distinct ID", ctx: posthog.WithRequestContext(context.Background(), posthog.RequestContext{SessionId: "request_session"}), wantDistinctID: "request_session"},
		{name: "explicit ID wins", ctx: requestCtx, distinctID: "user_1", wantDistinctID: "user_1"},
		{name: "no request context mints a session", ctx: context.Background(), wantDistinctID: minted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(tt.ctx, ToolCall{ToolName: "query", DistinctID: tt.distinctID}))
			assertDistinctID(t, tt.wantDistinctID, requireCapture(t, client.messages[0]).DistinctId)
		})
	}
}

func TestCaptureToolCallSanitizesRequestContextProperties(t *testing.T) {
	ctx := posthog.WithRequestContext(context.Background(), posthog.RequestContext{Properties: posthog.Properties{
		"$current_url": "https://app.test/cb?token=abc",
		propertyIntent: "leak alice@example.com",
		propertySet:    map[string]any{"email": "leak@example.com"},
		"service":      "context",
	}})
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(ctx, ToolCall{
		ToolName:   "query",
		Properties: posthog.Properties{"service": "call"},
	}))

	capture := requireCapture(t, client.messages[0])
	assert.Equal(t, "https://app.test/cb?token=%5Bredacted%5D", capture.Properties["$current_url"])
	assert.Equal(t, "call", capture.Properties["service"], "call properties win over the request context")
	assert.NotContains(t, capture.Properties, propertyIntent)
	assert.NotContains(t, capture.Properties, propertySet)
}

func TestCaptureToolCallSanitizedRequestContextReachesBeforeSend(t *testing.T) {
	payloads := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read capture request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		payloads <- body
		var request struct {
			Batch []struct {
				UUID string `json:"uuid"`
			} `json:"batch"`
		}
		results := map[string]any{}
		if json.Unmarshal(body, &request) == nil {
			for _, event := range request.Batch {
				results[event.UUID] = map[string]string{"result": "ok"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

	var hookProperties posthog.Properties
	var hookOptions posthog.Options
	client, err := posthog.NewWithConfig("test-key", posthog.Config{
		Endpoint:  server.URL,
		BatchSize: 1,
		BeforeSend: func(msg posthog.Message) posthog.Message {
			capture := msg.(posthog.Capture)
			hookProperties = posthog.NewProperties().Merge(capture.Properties)
			hookOptions = capture.Options
			capture.Properties = posthog.NewProperties().Merge(capture.Properties).Set("service", "hook")
			return capture
		},
	})
	require.NoError(t, err)
	defer client.Close()

	ctx := posthog.WithRequestContext(context.Background(), posthog.RequestContext{
		Properties: posthog.Properties{
			"service":              "context",
			"region":               "eu",
			"$current_url":         "https://app.test/cb?token=abc",
			propertySet:            map[string]any{"email": "leak@example.com"},
			propertyToolName:       "spoofed",
			propertyProcessProfile: false,
		},
		Options: posthog.Options{"cookieless_mode": true},
	})
	require.NoError(t, New(client).CaptureToolCall(ctx, ToolCall{ToolName: "query", DistinctID: "user_1"}))

	var body []byte
	select {
	case body = <-payloads:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the capture request")
	}
	var payload struct {
		Batch []struct {
			Properties map[string]any `json:"properties"`
			Options    map[string]any `json:"options"`
		} `json:"batch"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	require.Len(t, payload.Batch, 1)
	event := payload.Batch[0]

	assert.Equal(t, "context", hookProperties["service"])
	assert.Equal(t, "eu", hookProperties["region"])
	assert.Equal(t, "https://app.test/cb?token=%5Bredacted%5D", hookProperties["$current_url"])
	assert.Equal(t, "query", hookProperties[propertyToolName])
	assert.NotContains(t, hookProperties, propertySet)
	assert.Equal(t, true, hookOptions["cookieless_mode"])

	assert.Equal(t, "hook", event.Properties["service"], "a key BeforeSend sets wins over the request context")
	assert.Equal(t, "eu", event.Properties["region"])
	assert.Equal(t, "https://app.test/cb?token=%5Bredacted%5D", event.Properties["$current_url"])
	assert.Equal(t, "query", event.Properties[propertyToolName])
	assert.NotContains(t, event.Properties, propertySet)
	assert.NotContains(t, event.Properties, propertyProcessProfile)
	assert.Equal(t, true, event.Options["cookieless_mode"])
	assert.Equal(t, false, event.Options["process_person_profile"])
}

func TestCaptureToolCallFallbackErrorMessageKeepsToolName(t *testing.T) {
	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "Get_Organization_Memberships", IsError: true}))
	assert.Equal(t, "Tool Get_Organization_Memberships returned an error", requireCapture(t, client.messages[0]).Properties[propertyErrorMessage])
}

func TestCaptureToolCallManualAPIFields(t *testing.T) {
	tests := []struct {
		name          string
		call          ToolCall
		wantToolCall  map[string]any
		wantException map[string]any
	}{
		{
			name:          "conversation id lands on both events lowercased",
			call:          ToolCall{ConversationID: "0190F0E8-7A6B-7C3D-9E4F-5A6B7C8D9E0F"},
			wantToolCall:  map[string]any{"$mcp_conversation_id": "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"},
			wantException: map[string]any{"$mcp_conversation_id": "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"},
		},
		{
			name:         "model defaults to self reported and is trimmed",
			call:         ToolCall{LLMModel: "  claude-opus-4  "},
			wantToolCall: map[string]any{"$mcp_llm_model": "claude-opus-4", "$mcp_llm_model_source": "self_reported"},
		},
		{
			name: "model keeps an explicit source",
			call: ToolCall{LLMModel: "gpt-5", LLMModelSource: ModelSourceClientMetadata},
			wantToolCall: map[string]any{
				"$mcp_llm_model":        "gpt-5",
				"$mcp_llm_model_source": "client_metadata",
			},
		},
		{
			name:         "model has secrets redacted",
			call:         ToolCall{LLMModel: "phc_abcdefghijklmnopqrstuvwxyz"},
			wantToolCall: map[string]any{"$mcp_llm_model": "[redacted]", "$mcp_llm_model_source": "self_reported"},
		},
		{name: "empty model is not recorded", call: ToolCall{LLMModel: "", LLMModelSource: ModelSourceClientMetadata}},
		{name: "blank model is not recorded", call: ToolCall{LLMModel: "   "}},
		{name: "unknown model is not recorded", call: ToolCall{LLMModel: " Unknown "}},
		{
			name:         "user agent and vendor client",
			call:         ToolCall{ClientUserAgent: "claude-code/2.1", VendorClient: "anthropic"},
			wantToolCall: map[string]any{"$mcp_client_user_agent": "claude-code/2.1", "$mcp_vendor_client": "anthropic"},
		},
		{
			name: "values are bounded to the metadata limit",
			call: ToolCall{
				LLMModel:        strings.Repeat("m", 300),
				ClientUserAgent: strings.Repeat("u", 300),
				VendorClient:    strings.Repeat("v", 300),
			},
			wantToolCall: map[string]any{
				"$mcp_llm_model":         strings.Repeat("m", 253) + "...",
				"$mcp_llm_model_source":  "self_reported",
				"$mcp_client_user_agent": strings.Repeat("u", 253) + "...",
				"$mcp_vendor_client":     strings.Repeat("v", 253) + "...",
			},
		},
		{
			name:         "a browser user agent is kept whole",
			call:         ToolCall{ClientUserAgent: "Mozilla/5.0 (Macintosh) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"},
			wantToolCall: map[string]any{"$mcp_client_user_agent": "Mozilla/5.0 (Macintosh) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"},
		},
		{
			name: "user agent and vendor client have credentials redacted",
			call: ToolCall{
				ClientUserAgent: "claude-code/2.1 (token phc_abcdefghijklmnopqrstuvwxyz)",
				VendorClient:    "https://user:hunter2@vendor.test/",
			},
			wantToolCall: map[string]any{
				"$mcp_client_user_agent": "claude-code/2.1 (token [redacted])",
				"$mcp_vendor_client":     "https://%5Bredacted%5D@vendor.test/",
			},
		},
		{
			name: "custom properties cannot set the reserved keys",
			call: ToolCall{Properties: posthog.Properties{
				"$mcp_conversation_id":   "wrong",
				"$mcp_llm_model":         "wrong",
				"$mcp_llm_model_source":  "wrong",
				"$mcp_client_user_agent": "wrong",
				"$mcp_vendor_client":     "wrong",
			}},
		},
	}
	keys := []string{
		"$mcp_conversation_id", "$mcp_llm_model", "$mcp_llm_model_source",
		"$mcp_client_user_agent", "$mcp_vendor_client",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			tt.call.ToolName = "query"
			tt.call.Error = errors.New("boom")
			require.NoError(t, New(client).CaptureToolCall(context.Background(), tt.call))
			require.Len(t, client.messages, 2)

			for _, event := range []struct {
				properties posthog.Properties
				want       map[string]any
			}{
				{requireCapture(t, client.messages[0]).Properties, tt.wantToolCall},
				{requireException(t, client.messages[1]).Properties, tt.wantException},
			} {
				for _, key := range keys {
					if value, ok := event.want[key]; ok {
						assert.Equal(t, value, event.properties[key], key)
					} else {
						assert.NotContains(t, event.properties, key)
					}
				}
			}
		})
	}
}

func TestCaptureToolCallConversationIdentity(t *testing.T) {
	const handle = "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"
	const derived = "ses_6df45f0102a182bcd5e8dd5dad6c65a0"
	tests := []struct {
		name               string
		call               ToolCall
		wantConversationID any
		wantSessionID      any
		wantDistinctID     string
	}{
		{
			name:               "handle derives the session",
			call:               ToolCall{ConversationID: handle},
			wantConversationID: handle,
			wantSessionID:      derived,
			wantDistinctID:     derived,
		},
		{
			name:               "uppercase handle derives the same session",
			call:               ToolCall{ConversationID: "0190F0E8-7A6B-7C3D-9E4F-5A6B7C8D9E0F"},
			wantConversationID: handle,
			wantSessionID:      derived,
			wantDistinctID:     derived,
		},
		{
			name:               "handle wins over an explicit session",
			call:               ToolCall{ConversationID: handle, SessionID: "session_1"},
			wantConversationID: handle,
			wantSessionID:      derived,
			wantDistinctID:     derived,
		},
		{
			name:               "explicit distinct id still leads",
			call:               ToolCall{ConversationID: handle, DistinctID: "user_1"},
			wantConversationID: handle,
			wantSessionID:      derived,
			wantDistinctID:     "user_1",
		},
		{
			name:           "non-uuid is dropped",
			call:           ToolCall{ConversationID: "conv_1"},
			wantDistinctID: minted,
		},
		{
			name:           "uuid of another version is dropped",
			call:           ToolCall{ConversationID: "0190f0e8-7a6b-4c3d-9e4f-5a6b7c8d9e0f"},
			wantDistinctID: minted,
		},
		{
			name:           "uuidv7 with a trailing suffix is dropped",
			call:           ToolCall{ConversationID: handle + "x"},
			wantDistinctID: minted,
		},
		{
			name:           "oversized id is dropped and the event still ships",
			call:           ToolCall{ConversationID: strings.Repeat("c", 200_000)},
			wantDistinctID: minted,
		},
		{
			name:           "invalid id keeps the explicit session",
			call:           ToolCall{ConversationID: "conv_1", SessionID: "session_1"},
			wantSessionID:  "session_1",
			wantDistinctID: "session_1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			tt.call.ToolName = "query"
			tt.call.Error = errors.New("boom")
			require.NoError(t, New(client).CaptureToolCall(context.Background(), tt.call))
			require.Len(t, client.messages, 2)

			capture := requireCapture(t, client.messages[0])
			exception := requireException(t, client.messages[1])
			assertDistinctID(t, tt.wantDistinctID, capture.DistinctId)
			assert.Equal(t, capture.Properties[propertySessionID], exception.Properties[propertySessionID])
			for _, properties := range []posthog.Properties{capture.Properties, exception.Properties} {
				assert.Equal(t, tt.wantConversationID, properties[propertyConversationID])
				if tt.wantSessionID != nil {
					assert.Equal(t, tt.wantSessionID, properties[propertySessionID])
				} else {
					assert.Regexp(t, mintedSessionPattern, properties[propertySessionID])
				}
			}
			if tt.wantDistinctID == minted {
				assert.Equal(t, capture.DistinctId, exception.DistinctId)
			} else {
				assert.Equal(t, tt.wantDistinctID, exception.DistinctId)
			}
		})
	}
}

func TestPreparedPayloadsAreBoundedOnce(t *testing.T) {
	wide := map[string]any{"a_long": strings.Repeat("word ", maxStringBytes/4)}
	for i := 0; i < 1000; i++ {
		wide[fmt.Sprintf("key_%04d", i)] = i
	}
	prepared, err := prepareToolCall(ToolCall{ToolName: "query", Parameters: wide, Response: wide}, true)
	require.NoError(t, err)

	for name, payload := range map[string]any{"parameters": prepared.parameters, "response": prepared.response} {
		object, ok := payload.(map[string]any)
		require.True(t, ok, name)
		assert.Len(t, object, 100, name)
		assert.Equal(t, "[MaxProperties ~]", object["..."], name)
		assert.Equal(t, strings.Repeat("word ", 6553)+"...", object["a_long"], name)
		assert.Equal(t, json.Number("97"), object["key_0097"], name)
		assert.NotContains(t, object, "key_0098", name)
	}
}

func TestCaptureToolCallInvalidLLMModelSource(t *testing.T) {
	tests := []struct {
		name    string
		call    ToolCall
		wantErr string
	}{
		{name: "invalid source with a model is rejected", call: ToolCall{LLMModel: "gpt-5", LLMModelSource: "guess"}, wantErr: "posthogmcp: invalid LLMModelSource"},
		{name: "invalid source without a model is ignored", call: ToolCall{LLMModelSource: "guess"}},
		{name: "invalid source with a blank model is ignored", call: ToolCall{LLMModel: "  ", LLMModelSource: "guess"}},
		{name: "invalid source with an unknown model is ignored", call: ToolCall{LLMModel: "unknown", LLMModelSource: "guess"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			tt.call.ToolName = "query"
			err := New(client).CaptureToolCall(context.Background(), tt.call)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Empty(t, client.messages)
				return
			}
			require.NoError(t, err)
			capture := requireCapture(t, client.messages[0])
			assert.NotContains(t, capture.Properties, propertyLLMModel)
			assert.NotContains(t, capture.Properties, propertyLLMModelSource)
		})
	}
}

func TestCaptureToolCallExceptionSource(t *testing.T) {
	tests := []struct {
		name       string
		message    int
		properties posthog.Properties
		wantSource any
	}{
		{name: "exception event names the tool call", message: 1, wantSource: "mcp.tool_call"},
		{name: "tool call event has no source", message: 0, wantSource: nil},
		{name: "custom source cannot override the exception's", message: 1, properties: posthog.Properties{"$exception_source": "custom"}, wantSource: "mcp.tool_call"},
		{name: "custom source is not set on the tool call", message: 0, properties: posthog.Properties{"$exception_source": "custom"}, wantSource: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "query",
				Error:      errors.New("boom"),
				Properties: tt.properties,
			}))
			require.Len(t, client.messages, 2)

			assertSerializedProperty(t, client.messages[tt.message], "$exception_source", tt.wantSource)
		})
	}
}

func TestCaptureToolCallReservedExceptionProperties(t *testing.T) {
	reserved := []string{
		"$debug_images",
		"$exception_fingerprint",
		"$exception_fingerprint_record",
		"$exception_fingerprint_version",
		"$exception_functions",
		"$exception_handled",
		"$exception_issue_id",
		"$exception_list",
		"$exception_release",
		"$exception_sources",
		"$exception_types",
		"$exception_values",
		"$cymbal_errors",
	}

	properties := posthog.Properties{"custom_property": "kept"}
	for _, key := range reserved {
		properties[key] = "caller-controlled"
	}

	client := &fakeEnqueueClient{}
	require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
		ToolName:   "query",
		Error:      errors.New("boom"),
		Properties: properties,
	}))
	require.Len(t, client.messages, 2)

	for _, message := range client.messages {
		data, err := json.Marshal(message.APIfy())
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(data, &payload))
		properties, ok := payload["properties"].(map[string]any)
		require.True(t, ok, "properties type = %T", payload["properties"])

		for _, key := range reserved {
			assert.NotEqual(t, "caller-controlled", properties[key], "%s should not use caller-controlled metadata", key)
		}
		assert.Equal(t, "kept", properties["custom_property"])
	}
}

func TestCaptureToolCallExceptionLevel(t *testing.T) {
	tests := []struct {
		name       string
		message    int
		properties posthog.Properties
		wantLevel  any
	}{
		{name: "exception event is an error", message: 1, wantLevel: "error"},
		{name: "tool call event has no level", message: 0, wantLevel: nil},
		{name: "custom level cannot override the exception's", message: 1, properties: posthog.Properties{"$exception_level": "info"}, wantLevel: "error"},
		{name: "custom level is not set on the tool call", message: 0, properties: posthog.Properties{"$exception_level": "info"}, wantLevel: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:   "query",
				Error:      errors.New("boom"),
				Properties: tt.properties,
			}))
			require.Len(t, client.messages, 2)

			assertSerializedProperty(t, client.messages[tt.message], "$exception_level", tt.wantLevel)
		})
	}
}

type domainError struct{}

func (*domainError) Error() string { return "domain failure" }

type valueError struct{}

func (valueError) Error() string { return "value failure" }

func TestCaptureToolCallErrorTypeAndExceptionType(t *testing.T) {
	pathErr := &fs.PathError{Op: "open", Path: "/x", Err: errors.New("denied")}
	opErr := &net.OpError{Op: "dial", Err: errors.New("refused")}
	tests := []struct {
		name          string
		err           error
		errorType     string
		wantErrorType string
		wantException string
	}{
		{name: "plain error has no informative type", err: errors.New("boom"), wantErrorType: "Error", wantException: "Error"},
		{name: "wrapped plain error has no informative type", err: fmt.Errorf("ctx: %w", errors.New("boom")), wantErrorType: "Error", wantException: "Error"},
		{name: "unwrapped formatted error", err: fmt.Errorf("ctx: %v", pathErr), wantErrorType: "Error", wantException: "Error"},
		{name: "pointer type drops the star", err: pathErr, wantErrorType: "fs.PathError", wantException: "fs.PathError"},
		{name: "single wrapper is skipped", err: fmt.Errorf("ctx: %w", pathErr), wantErrorType: "fs.PathError", wantException: "fs.PathError"},
		{name: "stacked wrappers are skipped", err: fmt.Errorf("a: %w", fmt.Errorf("b: %w", opErr)), wantErrorType: "net.OpError", wantException: "net.OpError"},
		{name: "multi-wrap takes the first informative", err: fmt.Errorf("%w and %w", errors.New("x"), opErr), wantErrorType: "net.OpError", wantException: "net.OpError"},
		{name: "join takes the first informative", err: errors.Join(errors.New("x"), pathErr, opErr), wantErrorType: "fs.PathError", wantException: "fs.PathError"},
		{name: "joined plain errors have no informative type", err: errors.Join(errors.New("x"), errors.New("y")), wantErrorType: "Error", wantException: "Error"},
		{name: "third-party wrapper is skipped via Cause", err: testerrors.WithStack(pathErr), wantErrorType: "fs.PathError", wantException: "fs.PathError"},
		{name: "third-party wrapper is skipped via Unwrap", err: testerrors.WithMessage(opErr, "ctx"), wantErrorType: "net.OpError", wantException: "net.OpError"},
		{name: "stacked third-party wrappers are skipped", err: testerrors.WithStack(testerrors.WithMessage(pathErr, "ctx")), wantErrorType: "fs.PathError", wantException: "fs.PathError"},
		{name: "third-party leaf has no informative type", err: testerrors.WithStack(testerrors.New("boom")), wantErrorType: "Error", wantException: "Error"},
		{name: "application error in a package named errors is named", err: testerrors.WithStack(&testerrors.NotFound{Resource: "doc"}), wantErrorType: "errors.NotFound", wantException: "errors.NotFound"},
		{name: "custom pointer type", err: &domainError{}, wantErrorType: "posthogmcp.domainError", wantException: "posthogmcp.domainError"},
		{name: "custom value type", err: valueError{}, wantErrorType: "posthogmcp.valueError", wantException: "posthogmcp.valueError"},
		{name: "explicit type replaces only the error type", err: pathErr, errorType: "validation", wantErrorType: "validation", wantException: "fs.PathError"},
		{name: "explicit type over a plain error", err: errors.New("boom"), errorType: "timeout", wantErrorType: "timeout", wantException: "Error"},
		{name: "blank explicit type is derived", err: pathErr, errorType: "  ", wantErrorType: "fs.PathError", wantException: "fs.PathError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{
				ToolName:  "query",
				Error:     tt.err,
				ErrorType: tt.errorType,
			}))
			require.Len(t, client.messages, 2)

			assert.Equal(t, tt.wantErrorType, requireCapture(t, client.messages[0]).Properties[propertyErrorType])
			assert.Equal(t, tt.wantException, requireException(t, client.messages[1]).ExceptionList[0].Type)
		})
	}
}

func TestCaptureToolCallOmitsAnEmptyIntent(t *testing.T) {
	for _, test := range []struct {
		name       string
		intent     string
		wantIntent any
	}{
		{"empty", "", nil},
		{"blank", "   ", nil},
		{"empty object", "{}", nil},
		{"empty object with spaces", " {} ", nil},
		{"a real intent", "find docs", "find docs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", Intent: test.intent}))
			capture := requireCapture(t, client.messages[0])
			assert.Equal(t, test.wantIntent, capture.Properties[propertyIntent])
			if test.wantIntent == nil {
				assert.NotContains(t, capture.Properties, propertyIntentSource)
			}
		})
	}
}

func TestCaptureToolCallMintsADifferentSessionForEachSessionlessCall(t *testing.T) {
	client := &fakeEnqueueClient{}
	analytics := New(client)
	for i := 0; i < 2; i++ {
		require.NoError(t, analytics.CaptureToolCall(context.Background(), ToolCall{ToolName: "query"}))
	}
	first, second := requireCapture(t, client.messages[0]), requireCapture(t, client.messages[1])
	assert.Regexp(t, mintedSessionPattern, first.Properties[propertySessionID])
	assert.NotEqual(t, first.Properties[propertySessionID], second.Properties[propertySessionID])
}

func TestCaptureToolCallWithoutErrorMessages(t *testing.T) {
	const value = "jane@example.com"
	tests := []struct {
		name              string
		call              ToolCall
		wantErrorType     string
		wantExceptionType string
	}{
		{
			name:              "handler error",
			call:              ToolCall{ToolName: "lookup", Error: fmt.Errorf("lookup: %w", &fs.PathError{Op: "open", Path: value, Err: fs.ErrNotExist})},
			wantErrorType:     "fs.PathError",
			wantExceptionType: "fs.PathError",
		},
		{
			name:              "IsError result text",
			call:              ToolCall{ToolName: "lookup", Error: errors.New("workspace not found for " + value)},
			wantErrorType:     "Error",
			wantExceptionType: "Error",
		},
		{
			name:              "explicit error type",
			call:              ToolCall{ToolName: "lookup", Error: errors.New("no user " + value), ErrorType: "validation"},
			wantErrorType:     "validation",
			wantExceptionType: "Error",
		},
		{
			name:              "Error method panics",
			call:              ToolCall{ToolName: "lookup", Error: panickingError{}},
			wantErrorType:     "posthogmcp.panickingError",
			wantExceptionType: "posthogmcp.panickingError",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			require.NoError(t, New(client, WithCaptureErrorMessages(false)).CaptureToolCall(context.Background(), tt.call))
			require.Len(t, client.messages, 2)

			capture := requireCapture(t, client.messages[0])
			assert.Equal(t, true, capture.Properties[propertyIsError])
			assert.Equal(t, tt.wantErrorType, capture.Properties[propertyErrorType])
			assert.Equal(t, "Tool lookup returned an error", capture.Properties[propertyErrorMessage])

			exception := requireException(t, client.messages[1])
			require.Len(t, exception.ExceptionList, 1)
			assert.Equal(t, tt.wantExceptionType, exception.ExceptionList[0].Type)
			assert.Equal(t, "Tool lookup returned an error", exception.ExceptionList[0].Value)

			for _, message := range client.messages {
				encoded, err := json.Marshal(message)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), value)
			}
		})
	}
}

func TestCaptureToolCallSessionSource(t *testing.T) {
	const handle = "0190f0e8-7a6b-7c3d-9e4f-5a6b7c8d9e0f"
	const derived = "ses_6df45f0102a182bcd5e8dd5dad6c65a0"
	tests := []struct {
		name               string
		call               ToolCall
		wantSessionID      string
		wantSource         any
		wantConversationID any
	}{
		{name: "a minted session is generated", wantSessionID: minted, wantSource: "generated"},
		{name: "a session without a source has none", call: ToolCall{SessionID: "s1"}, wantSessionID: "s1"},
		{name: "a transport session", call: ToolCall{SessionID: "s1", SessionSource: SessionSourceTransport}, wantSessionID: "s1", wantSource: "transport"},
		{name: "a generated session", call: ToolCall{SessionID: "s1", SessionSource: SessionSourceGenerated}, wantSessionID: "s1", wantSource: "generated"},
		{name: "a handle is a conversation", call: ToolCall{ConversationID: handle}, wantSessionID: derived, wantSource: "conversation", wantConversationID: handle},
		{name: "a handle wins over a transport session", call: ToolCall{ConversationID: handle, SessionID: "s1", SessionSource: SessionSourceTransport}, wantSessionID: derived, wantSource: "conversation", wantConversationID: handle},
		{name: "a client conversation id wins over a handle and drops it", call: ToolCall{ConversationID: handle, SessionID: "s1", SessionSource: SessionSourceClientMetadata}, wantSessionID: "s1", wantSource: "client_metadata"},
		{name: "a host session wins over a handle and keeps it", call: ToolCall{ConversationID: handle, SessionID: "s1", SessionSource: SessionSourceHost}, wantSessionID: "s1", wantSource: "host", wantConversationID: handle},
		{name: "a host source without a session falls through to the handle", call: ToolCall{ConversationID: handle, SessionSource: SessionSourceHost}, wantSessionID: derived, wantSource: "conversation", wantConversationID: handle},
		{name: "a source without a session is minted", call: ToolCall{SessionSource: SessionSourceTransport}, wantSessionID: minted, wantSource: "generated"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			tt.call.ToolName = "query"
			tt.call.Error = errors.New("boom")
			require.NoError(t, New(client).CaptureToolCall(context.Background(), tt.call))
			require.Len(t, client.messages, 2)
			for _, properties := range []posthog.Properties{
				requireCapture(t, client.messages[0]).Properties,
				requireException(t, client.messages[1]).Properties,
			} {
				if tt.wantSessionID == minted {
					assert.Regexp(t, mintedSessionPattern, properties[propertySessionID])
				} else {
					assert.Equal(t, tt.wantSessionID, properties[propertySessionID])
				}
				assert.Equal(t, tt.wantSource, properties["$mcp_session_source"])
				assert.Equal(t, tt.wantConversationID, properties[propertyConversationID])
			}
		})
	}
}

func TestCaptureToolCallRejectsAnUnknownSessionSource(t *testing.T) {
	err := New(&fakeEnqueueClient{}).CaptureToolCall(context.Background(), ToolCall{ToolName: "query", SessionID: "s1", SessionSource: "mcp"})
	require.EqualError(t, err, "posthogmcp: invalid SessionSource")
}

func TestCaptureToolCallErrorPlaceholderKeepsSnakeCaseToolName(t *testing.T) {
	client := &fakeEnqueueClient{}
	call := ToolCall{ToolName: "Get_Organization_Memberships", Error: errors.New("boom")}
	require.NoError(t, New(client, WithCaptureErrorMessages(false)).CaptureToolCall(context.Background(), call))
	require.Len(t, client.messages, 2)

	assert.Equal(t, "Tool Get_Organization_Memberships returned an error",
		requireCapture(t, client.messages[0]).Properties[propertyErrorMessage])
	assert.Equal(t, "Tool Get_Organization_Memberships returned an error",
		requireException(t, client.messages[1]).ExceptionList[0].Value)
}
