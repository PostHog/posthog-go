package posthog

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestEnqueueWithContext_AppliesRequestContextHeadersAndMetadata(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	req := httptest.NewRequest(http.MethodPost, "https://example.com/api/test?oauth_code=secret", nil)
	req.RemoteAddr = "10.0.0.2:4567"
	req.Header.Set("x-posthog-distinct-id", " frontend-user ")
	req.Header.Set("x-posthog-session-id", " frontend-session ")
	req.Header.Set("User-Agent", "TestAgent/1.0")
	ctx := WithFreshRequestContext(context.Background(), ExtractRequestContext(req, true))

	err := EnqueueWithContext(ctx, client, Capture{Event: "request-context-event"})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	require.Equal(t, "frontend-user", event["distinct_id"])
	properties := requireProperties(t, event)
	require.Equal(t, "frontend-session", event["session_id"])
	require.Equal(t, "https://example.com/api/test", properties[propertyCurrentURL])
	require.Equal(t, http.MethodPost, properties[propertyRequestMethod])
	require.Equal(t, "/api/test", properties[propertyRequestPath])
	require.Equal(t, "TestAgent/1.0", properties[propertyUserAgent])
	require.Equal(t, "10.0.0.2", properties[propertyIP])
	require.NotContains(t, requireOptions(t, event), "process_person_profile")
}

func TestEnqueueWithContext_ExplicitCaptureValuesOverrideContext(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{
		DistinctId: "context-user",
		SessionId:  "context-session",
		Properties: NewProperties().Set("shared", "context-value").Set("context-only", "context-only-value"),
	})

	err := EnqueueWithContext(ctx, client, Capture{
		DistinctId: "explicit-user",
		Event:      "explicit-event",
		Properties: NewProperties().Set("shared", "explicit-value").Set(propertySessionID, "explicit-session"),
	})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	require.Equal(t, "explicit-user", event["distinct_id"])
	properties := requireProperties(t, event)
	require.Equal(t, "explicit-session", event["session_id"])
	require.Equal(t, "explicit-value", properties["shared"])
	require.Equal(t, "context-only-value", properties["context-only"])
	require.NotContains(t, requireOptions(t, event), "process_person_profile")
}

func TestEnqueue_MissingIdentityWithoutRequestContextReturnsDistinctIdError(t *testing.T) {
	client, _ := NewWithConfig("test-key", Config{Transport: NoOpTransport()})
	defer client.Close()

	err := client.Enqueue(Capture{Event: "personless-event"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "DistinctId")
}

func TestEnqueueWithContext_MissingIdentityWithRequestContextCreatesPersonlessCapture(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{})
	err := EnqueueWithContext(ctx, client, Capture{Event: "personless-event"})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	distinctID, ok := event["distinct_id"].(string)
	require.True(t, ok)
	require.NoError(t, uuid.Validate(distinctID))
	require.Equal(t, false, requireOptions(t, event)["process_person_profile"])
}

func TestEnqueueWithContext_PersonlessCaptureSkipsSendFeatureFlags(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	logger := &captureLogger{}
	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime, Logger: logger})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{})
	err := EnqueueWithContext(ctx, client, Capture{
		Event:            "personless-event",
		SendFeatureFlags: SendFeatureFlags(true),
	})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	properties := requireProperties(t, event)
	require.NotContains(t, properties, "$active_feature_flags")
	for key := range properties {
		require.False(t, strings.HasPrefix(key, "$feature/"), "personless capture should not attach feature flag properties")
	}
	for _, warning := range logger.snapshot() {
		require.NotContains(t, warning, "Capture.SendFeatureFlags")
	}
}

func TestEnqueueWithContext_ExceptionUsesContextAndExplicitIdentity(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{
		DistinctId: "context-user",
		SessionId:  "context-session",
		Properties: NewProperties().Set("request", "metadata"),
	})

	err := EnqueueWithContext(ctx, client, Exception{
		DistinctId: "explicit-user",
		ExceptionList: []ExceptionItem{{
			Type:  "Error",
			Value: "boom",
		}},
	})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	require.Equal(t, "$exception", event["event"])
	properties := requireProperties(t, event)
	require.Equal(t, "explicit-user", event["distinct_id"])
	require.Equal(t, "context-session", event["session_id"])
	require.Equal(t, "metadata", properties["request"])
	require.NotContains(t, requireOptions(t, event), "process_person_profile")
}

func TestEnqueueWithContext_ExceptionFallsBackToRequestContext(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{
		DistinctId: "context-user",
		SessionId:  "context-session",
	})

	err := EnqueueWithContext(ctx, client, Exception{ExceptionList: []ExceptionItem{{Type: "Error", Value: "boom"}}})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	require.Equal(t, "context-user", event["distinct_id"])
	require.Equal(t, "context-session", event["session_id"])
	require.NotContains(t, requireOptions(t, event), "process_person_profile")
}

func TestEnqueue_ExceptionMissingIdentityWithoutRequestContextReturnsDistinctIdError(t *testing.T) {
	client, _ := NewWithConfig("test-key", Config{Transport: NoOpTransport()})
	defer client.Close()

	err := client.Enqueue(Exception{ExceptionList: []ExceptionItem{{Type: "Error", Value: "boom"}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "DistinctId")
}

func TestEnqueueWithContext_ExceptionMissingIdentityWithRequestContextCreatesPersonlessEvent(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{})
	err := EnqueueWithContext(ctx, client, Exception{ExceptionList: []ExceptionItem{{Type: "Error", Value: "boom"}}})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	distinctID, ok := event["distinct_id"].(string)
	require.True(t, ok)
	require.NoError(t, uuid.Validate(distinctID))
	require.Equal(t, false, requireOptions(t, event)["process_person_profile"])
}

func TestRequestContextMiddleware_TracingHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		opts        []RequestContextOption
		readHeaders bool
	}{
		"default":  {readHeaders: true},
		"enabled":  {opts: []RequestContextOption{WithCaptureTracingHeaders(true)}, readHeaders: true},
		"disabled": {opts: []RequestContextOption{WithCaptureTracingHeaders(false)}},
	} {
		t.Run(name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
			defer client.Close()

			handler := NewRequestContextMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				requestContext, ok := RequestContextFromContext(r.Context())
				require.True(t, ok)
				if tc.readHeaders {
					require.Equal(t, "header-user", requestContext.DistinctId)
					require.Equal(t, "header-session", requestContext.SessionId)
				} else {
					require.Empty(t, requestContext.DistinctId)
					require.Empty(t, requestContext.SessionId)
				}
				require.NoError(t, EnqueueWithContext(r.Context(), client, Capture{Event: "metadata-event"}))
			}), tc.opts...)

			req := httptest.NewRequest(http.MethodGet, "https://example.com/api/test?token=secret", nil)
			req.RemoteAddr = "10.0.0.2:1234"
			req.Header.Set(HeaderPostHogDistinctID, "header-user")
			req.Header.Set(HeaderPostHogSessionID, "header-session")
			req.Header.Set("User-Agent", "TestAgent/1.0")
			handler.ServeHTTP(httptest.NewRecorder(), req)

			event := readSingleBatchEvent(t, body)
			properties := requireProperties(t, event)
			require.Equal(t, "/api/test", properties[propertyRequestPath])
			require.Equal(t, "TestAgent/1.0", properties[propertyUserAgent])
			require.Equal(t, "10.0.0.2", properties[propertyIP])
			if tc.readHeaders {
				require.Equal(t, "header-user", event["distinct_id"])
				require.Equal(t, "header-session", event["session_id"])
				return
			}
			distinctID, ok := event["distinct_id"].(string)
			require.True(t, ok)
			require.NoError(t, uuid.Validate(distinctID))
			require.Equal(t, false, requireOptions(t, event)["process_person_profile"])
			require.NotContains(t, event, "session_id")
		})
	}
}

func TestRequestContextMiddleware_SanitizesHeaders(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	handler := NewRequestContextMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		require.NoError(t, EnqueueWithContext(r.Context(), client, Capture{Event: "sanitized-event"}))
	}), WithCaptureTracingHeaders(true))

	req := httptest.NewRequest(http.MethodGet, "https://example.com/api/test", nil)
	req.Header.Set(HeaderPostHogDistinctID, " \u0000\u0001\u0002 ")
	req.Header.Set(HeaderPostHogSessionID, "  "+strings.Repeat("s", 1200)+"\u0000  ")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	event := readSingleBatchEvent(t, body)
	distinctID, ok := event["distinct_id"].(string)
	require.True(t, ok)
	require.NoError(t, uuid.Validate(distinctID))
	require.Equal(t, strings.Repeat("s", maxRequestContextValueLength), event["session_id"])
}

func TestRequestContextMiddleware_ConcurrentRequestsDoNotLeak(t *testing.T) {
	results := map[string]RequestContext{}
	var mu sync.Mutex

	handler := NewRequestContextMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		requestContext, ok := RequestContextFromContext(r.Context())
		require.True(t, ok)
		mu.Lock()
		results[r.URL.Path] = requestContext
		mu.Unlock()
	}), WithCaptureTracingHeaders(true))

	first := httptest.NewRequest(http.MethodGet, "https://example.com/first", nil)
	first.Header.Set(HeaderPostHogDistinctID, "user-a")
	first.Header.Set(HeaderPostHogSessionID, "session-a")
	second := httptest.NewRequest(http.MethodGet, "https://example.com/second", nil)
	second.Header.Set(HeaderPostHogDistinctID, "user-b")
	second.Header.Set(HeaderPostHogSessionID, "session-b")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), first)
	}()
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), second)
	}()
	wg.Wait()

	require.Equal(t, "user-a", results["/first"].DistinctId)
	require.Equal(t, "session-a", results["/first"].SessionId)
	require.Equal(t, "user-b", results["/second"].DistinctId)
	require.Equal(t, "session-b", results["/second"].SessionId)
}

func TestEnqueueWithContext_PersonlessCaptureDefaultPropertiesCannotEnablePersonProfiles(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{
		Endpoint:               server.URL,
		BatchSize:              1,
		now:                    mockTime,
		DefaultEventProperties: NewProperties().Set(propertyProcessPersonProfile, true).Set("service", "api"),
	})
	defer client.Close()

	ctx := WithFreshRequestContext(context.Background(), RequestContext{})
	err := EnqueueWithContext(ctx, client, Capture{Event: "personless-event"})
	require.NoError(t, err)

	event := readSingleBatchEvent(t, body)
	properties := requireProperties(t, event)
	require.Equal(t, false, requireOptions(t, event)["process_person_profile"])
	require.Equal(t, "api", properties["service"])
}

func TestParseDebugStackFramesUsesCanonicalBottomUpOrder(t *testing.T) {
	// Regression guard for the canonical wire order on the panic-recovery
	// path: debug.Stack prints innermost first, so without the reversal the
	// panic site would sit at frames[0] while GetStackTrace puts it last.
	var stack []byte
	func() {
		defer func() {
			recover()
			stack = debug.Stack()
		}()
		panic("boom")
	}()

	frames := parseDebugStackFrames(stack)
	if len(frames) < 2 {
		t.Fatalf("expected multiple frames, got %d", len(frames))
	}

	first := frames[0].Function
	last := frames[len(frames)-1].Function
	if !strings.Contains(last, "TestParseDebugStackFramesUsesCanonicalBottomUpOrder") {
		t.Fatalf("expected panic-adjacent frame last, got first=%q last=%q", first, last)
	}
	if strings.Contains(first, "TestParseDebugStackFramesUsesCanonicalBottomUpOrder.func") {
		t.Fatalf("panic site must not be first: first=%q", first)
	}
}

func TestParseDebugStackFramesReportsFunctionNamesOnly(t *testing.T) {
	tests := []struct {
		line string
		want string
	}{
		{"main.(*api).charge(0x800783d1342c0?, 0x42775b?, {0xd6a020?, 0x60?, 0x31783cd81008?})", "main.(*api).charge"},
		{"main.api.charge({{0x0?, 0x0?}}, {0x0?, 0x1000000?})", "main.api.charge"},
		{"main.generic[...](0x1000000?)", "main.generic[...]"},
		{"main.(*box[...]).get(0x0?, {0x0?, 0x0?})", "main.(*box[...]).get"},
		{"main.inlined(...)", "main.inlined"},
		{"main.main.func1.1()", "main.main.func1.1"},
		{"example.com/p/yaml%2ev3.Boom(...)", "example.com/p/yaml%2ev3.Boom"},
		{"created by net/http.(*Server).Serve in goroutine 115", "net/http.(*Server).Serve"},
		{"created by main.main", "main.main"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			stack := "goroutine 1 [running]:\n" +
				"panic({0x1?, 0x2?})\n\t/go/src/runtime/panic.go:860 +0x13a\n" +
				tt.line + "\n\t/app/main.go:12 +0x1d\n"

			frames := parseDebugStackFrames([]byte(stack))

			require.Len(t, frames, 1)
			require.Equal(t, tt.want, frames[0].Function)
		})
	}
}

type panickingCharger struct{ runtimeName string }

//go:noinline
func (c *panickingCharger) charge(id string, items []int) {
	pc, _, _, _ := runtime.Caller(0)
	c.runtimeName = runtime.FuncForPC(pc).Name()
	panic("boom")
}

func TestRequestContextMiddleware_PanicFramesMatchRuntimeFunctionNames(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	charger := &panickingCharger{}
	handler := NewRequestContextMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		charger.charge(r.URL.Path, []int{1, 2, 3})
	}), WithCapturePanics(client))

	require.Panics(t, func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/pay", nil))
	})

	properties := requireProperties(t, readSingleBatchEvent(t, body))
	exception := properties["$exception_list"].([]interface{})[0].(map[string]interface{})
	frames := exception["stacktrace"].(map[string]interface{})["frames"].([]interface{})
	require.NotEmpty(t, frames)

	for _, frame := range frames {
		function := frame.(map[string]interface{})["function"].(string)
		require.False(t, strings.HasSuffix(function, ")"), function)
		require.NotContains(t, function, "created by ")
		require.NotContains(t, function, " in goroutine ")
	}

	// Canonical wire order puts the panic site last.
	require.Equal(t, charger.runtimeName, frames[len(frames)-1].(map[string]interface{})["function"])
}

func TestRequestContextMiddleware_CapturesPanicsWithRequestContextAndRethrows(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	handler := NewRequestContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		panic(errors.New("boom"))
	}), WithCapturePanics(client), WithCaptureTracingHeaders(true))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/api/test", nil)
	req.RemoteAddr = "10.0.0.2:1234"
	req.Header.Set(HeaderPostHogDistinctID, "client-user")
	req.Header.Set(HeaderPostHogSessionID, "client-session")
	require.Panics(t, func() { handler.ServeHTTP(httptest.NewRecorder(), req) })

	event := readSingleBatchEvent(t, body)
	require.Equal(t, "$exception", event["event"])
	properties := requireProperties(t, event)
	require.Equal(t, "client-user", event["distinct_id"])
	require.Equal(t, "client-session", event["session_id"])
	require.Equal(t, float64(http.StatusServiceUnavailable), properties[propertyResponseStatusCode])
	require.Equal(t, exceptionSourceHTTPRecoverMiddle, properties[propertyExceptionSource])
	requireExceptionStackContainsFunction(t, properties, "TestRequestContextMiddleware_CapturesPanicsWithRequestContextAndRethrows")
}

func TestRequestContextMiddleware_PanicCaptureFailuresDoNotReplaceOriginalPanic(t *testing.T) {
	originalPanic := errors.New("original application panic")

	tests := []struct {
		name string
		opts []RequestContextOption
	}{
		{
			name: "enqueue panics",
			opts: []RequestContextOption{WithCapturePanics(panickingEnqueueClient{})},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := NewRequestContextMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic(originalPanic)
			}), tt.opts...)

			req := httptest.NewRequest(http.MethodGet, "https://example.com/panic", nil)
			require.PanicsWithValue(t, originalPanic, func() {
				handler.ServeHTTP(httptest.NewRecorder(), req)
			})
		})
	}
}

func TestRequestContextMiddleware_PanicCaptureUsesFirstResponseStatus(t *testing.T) {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	defer client.Close()

	handler := NewRequestContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.WriteHeader(http.StatusTeapot)
		panic(errors.New("boom"))
	}), WithCapturePanics(client))

	req := httptest.NewRequest(http.MethodGet, "https://example.com/panic", nil)
	require.Panics(t, func() { handler.ServeHTTP(httptest.NewRecorder(), req) })

	event := readSingleBatchEvent(t, body)
	properties := requireProperties(t, event)
	require.Equal(t, float64(http.StatusTooManyRequests), properties[propertyResponseStatusCode])
}

func TestResponseStatusWriterTracksFirstStatusAndUnwraps(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := &responseStatusWriter{ResponseWriter: recorder, statusCode: http.StatusOK}

	require.Same(t, recorder, writer.Unwrap())
	writer.WriteHeader(http.StatusAccepted)
	writer.WriteHeader(http.StatusInternalServerError)
	require.Equal(t, http.StatusAccepted, writer.statusCode)
}

func TestRequestContextMiddleware_PanicWriterDoesNotAdvertiseUnsupportedOptionalInterfaces(t *testing.T) {
	var report optionalInterfaceReport
	handler := NewRequestContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		report = captureOptionalInterfaceReport(w)
	}), WithCapturePanics(&fakeEnqueueClient{}))

	handler.ServeHTTP(newMinimalResponseWriter(), httptest.NewRequest(http.MethodGet, "https://example.com", nil))

	require.False(t, report.flusher)
	require.False(t, report.hijacker)
	require.False(t, report.pusher)
	require.False(t, report.readerFrom)
}

func TestRequestContextMiddleware_PanicWriterPreservesSupportedOptionalInterfaces(t *testing.T) {
	writer := &allOptionalResponseWriter{minimalResponseWriter: newMinimalResponseWriter()}
	var report optionalInterfaceReport
	handler := NewRequestContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		report = captureOptionalInterfaceReport(w)
		w.(http.Flusher).Flush()
		_, _, _ = w.(http.Hijacker).Hijack()
		require.NoError(t, w.(http.Pusher).Push("/asset.css", nil))
		_, err := w.(io.ReaderFrom).ReadFrom(strings.NewReader("body"))
		require.NoError(t, err)
	}), WithCapturePanics(&fakeEnqueueClient{}))

	handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "https://example.com", nil))

	require.True(t, report.flusher)
	require.True(t, report.hijacker)
	require.True(t, report.pusher)
	require.True(t, report.readerFrom)
	require.True(t, writer.flushed)
	require.True(t, writer.hijacked)
	require.Equal(t, "/asset.css", writer.pushedTarget)
	require.True(t, writer.readFromCalled)
}

type panickingEnqueueClient struct{}

func (panickingEnqueueClient) Enqueue(Message) error {
	panic("enqueue panic")
}

func (panickingEnqueueClient) EnqueueWithContext(context.Context, Message) error {
	panic("enqueue with context panic")
}

func readSingleBatchEvent(t *testing.T, body <-chan []byte) map[string]interface{} {
	t.Helper()

	select {
	case payload := <-body:
		var decoded map[string]interface{}
		require.NoError(t, json.Unmarshal(payload, &decoded))
		batch, ok := decoded["batch"].([]interface{})
		require.True(t, ok)
		require.Len(t, batch, 1)
		event, ok := batch[0].(map[string]interface{})
		require.True(t, ok)
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for batch payload")
		return nil
	}
}

func requireProperties(t *testing.T, event map[string]interface{}) map[string]interface{} {
	t.Helper()
	properties, ok := event["properties"].(map[string]interface{})
	require.True(t, ok)
	return properties
}

// The builder lifts sentinels out of properties: $session_id/$window_id become
// top-level fields, the option sentinels move into options. Assert them there.
func requireOptions(t *testing.T, event map[string]interface{}) map[string]interface{} {
	t.Helper()
	options, ok := event["options"].(map[string]interface{})
	require.True(t, ok, "event is missing its options object")
	return options
}

func requireExceptionStackContainsFunction(t *testing.T, properties map[string]interface{}, functionName string) {
	t.Helper()
	exceptionList, ok := properties["$exception_list"].([]interface{})
	require.True(t, ok)
	require.NotEmpty(t, exceptionList)
	exceptionItem, ok := exceptionList[0].(map[string]interface{})
	require.True(t, ok)
	stacktrace, ok := exceptionItem["stacktrace"].(map[string]interface{})
	require.True(t, ok)
	frames, ok := stacktrace["frames"].([]interface{})
	require.True(t, ok)
	for _, rawFrame := range frames {
		frame, ok := rawFrame.(map[string]interface{})
		require.True(t, ok)
		function, _ := frame["function"].(string)
		if strings.Contains(function, functionName) {
			return
		}
	}
	require.Failf(t, "missing panic frame", "expected stacktrace to contain function %q, got %#v", functionName, frames)
}

type optionalInterfaceReport struct {
	flusher    bool
	hijacker   bool
	pusher     bool
	readerFrom bool
}

func captureOptionalInterfaceReport(w http.ResponseWriter) optionalInterfaceReport {
	_, flusher := w.(http.Flusher)
	_, hijacker := w.(http.Hijacker)
	_, pusher := w.(http.Pusher)
	_, readerFrom := w.(io.ReaderFrom)
	return optionalInterfaceReport{
		flusher:    flusher,
		hijacker:   hijacker,
		pusher:     pusher,
		readerFrom: readerFrom,
	}
}

type minimalResponseWriter struct {
	header http.Header
	body   strings.Builder
	status int
}

func newMinimalResponseWriter() *minimalResponseWriter {
	return &minimalResponseWriter{header: http.Header{}, status: http.StatusOK}
}

func (w *minimalResponseWriter) Header() http.Header { return w.header }

func (w *minimalResponseWriter) Write(data []byte) (int, error) {
	return w.body.Write(data)
}

func (w *minimalResponseWriter) WriteHeader(statusCode int) { w.status = statusCode }

type allOptionalResponseWriter struct {
	*minimalResponseWriter
	flushed        bool
	hijacked       bool
	pushedTarget   string
	readFromCalled bool
}

func (w *allOptionalResponseWriter) Flush() { w.flushed = true }

func (w *allOptionalResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return nil, nil, nil
}

func (w *allOptionalResponseWriter) Push(target string, _ *http.PushOptions) error {
	w.pushedTarget = target
	return nil
}

func (w *allOptionalResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	w.readFromCalled = true
	return io.Copy(w.minimalResponseWriter, reader)
}

func TestPersonProfileOptionLayers(t *testing.T) {
	personless := func() context.Context {
		return WithFreshRequestContext(context.Background(), RequestContext{})
	}
	withOptions := func(options Options) func() context.Context {
		return func() context.Context {
			return WithFreshRequestContext(context.Background(), RequestContext{Options: options})
		}
	}
	tests := []struct {
		name           string
		defaults       Properties
		defaultOptions Options
		ctx            func() context.Context
		capture        Capture
		want           interface{}
	}{
		{
			name:     "event option over DefaultEventProperties",
			defaults: NewProperties().Set(propertyProcessPersonProfile, true),
			ctx:      context.Background,
			capture:  Capture{DistinctId: "user-1", Event: "e", Options: NewOptions().Set("process_person_profile", false)},
			want:     false,
		},
		{
			name:    "event option over the personless default",
			ctx:     personless,
			capture: Capture{Event: "e", Options: NewOptions().Set("process_person_profile", true)},
			want:    true,
		},
		{
			name:    "legacy event property does not override the personless option",
			ctx:     personless,
			capture: Capture{Event: "e", Properties: NewProperties().Set(propertyProcessPersonProfile, true)},
			want:    false,
		},
		{
			name:           "default option over the personless default",
			defaultOptions: NewOptions().Set("process_person_profile", true),
			ctx:            personless,
			capture:        Capture{Event: "e"},
			want:           true,
		},
		{
			name:           "context option over default option",
			defaultOptions: NewOptions().Set("process_person_profile", false),
			ctx:            withOptions(NewOptions().Set("process_person_profile", true)),
			capture:        Capture{DistinctId: "user-1", Event: "e"},
			want:           true,
		},
		{
			name:    "event option over context option",
			ctx:     withOptions(NewOptions().Set("process_person_profile", true)),
			capture: Capture{DistinctId: "user-1", Event: "e", Options: NewOptions().Set("process_person_profile", false)},
			want:    false,
		},
		{
			name:    "context option over the personless default",
			ctx:     withOptions(NewOptions().Set("process_person_profile", true)),
			capture: Capture{Event: "e"},
			want:    true,
		},
		{
			name:           "nil event option is filled by the default option",
			defaultOptions: NewOptions().Set("process_person_profile", true),
			ctx:            context.Background,
			capture:        Capture{DistinctId: "user-1", Event: "e", Options: NewOptions().Set("process_person_profile", nil)},
			want:           true,
		},
		{
			name:    "nil event option is filled by the context option",
			ctx:     withOptions(NewOptions().Set("process_person_profile", true)),
			capture: Capture{DistinctId: "user-1", Event: "e", Options: NewOptions().Set("process_person_profile", nil)},
			want:    true,
		},
		{
			name:           "default option over the legacy event property",
			defaultOptions: NewOptions().Set("process_person_profile", true),
			ctx:            context.Background,
			capture:        Capture{DistinctId: "user-1", Event: "e", Properties: NewProperties().Set(propertyProcessPersonProfile, false)},
			want:           true,
		},
		{
			name:    "context option over the legacy event property",
			ctx:     withOptions(NewOptions().Set("process_person_profile", false)),
			capture: Capture{DistinctId: "user-1", Event: "e", Properties: NewProperties().Set(propertyProcessPersonProfile, true)},
			want:    false,
		},
		{
			name:           "nil child option keeps the parent option",
			defaultOptions: NewOptions().Set("process_person_profile", true),
			ctx: func() context.Context {
				parent := withOptions(NewOptions().Set("process_person_profile", false))()
				return WithRequestContext(parent, RequestContext{Options: NewOptions().Set("process_person_profile", nil)})
			},
			capture: Capture{DistinctId: "user-1", Event: "e"},
			want:    false,
		},
		{
			name:           "typed-nil child option keeps the parent option",
			defaultOptions: NewOptions().Set("process_person_profile", true),
			ctx: func() context.Context {
				parent := withOptions(NewOptions().Set("process_person_profile", false))()
				return WithRequestContext(parent, RequestContext{Options: NewOptions().Set("process_person_profile", (*bool)(nil))})
			},
			capture: Capture{DistinctId: "user-1", Event: "e"},
			want:    false,
		},
		{
			name: "child context inherits parent options",
			ctx: func() context.Context {
				parent := withOptions(NewOptions().Set("process_person_profile", true))()
				return WithRequestContext(parent, RequestContext{Options: NewOptions().Set("cookieless_mode", true)})
			},
			capture: Capture{DistinctId: "user-1", Event: "e"},
			want:    true,
		},
		{
			name:    "identified event gets no personless default",
			ctx:     context.Background,
			capture: Capture{DistinctId: "user-1", Event: "e"},
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, _ := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventProperties: tt.defaults,
				DefaultEventOptions:    tt.defaultOptions,
			})
			defer client.Close()

			require.NoError(t, EnqueueWithContext(tt.ctx(), client, tt.capture))

			event := readSingleBatchEvent(t, body)
			require.Equal(t, tt.want, requireOptions(t, event)["process_person_profile"])
			require.NotContains(t, requireProperties(t, event), propertyProcessPersonProfile)
		})
	}
}

// TestIdentifyStylePersonProfile pins that an identify-style event takes
// process_person_profile from the call alone, defaults it to true, and beats
// every layer, on every emitter that can send one.
func TestIdentifyStylePersonProfile(t *testing.T) {
	type emitter struct {
		name    string
		capture bool
		build   func(distinctID string, options Options, properties Properties) Message
	}
	emitters := []emitter{
		{name: "Identify", build: func(_ string, o Options, p Properties) Message {
			return Identify{DistinctId: "user-1", Options: o, EventProperties: p}
		}},
		{name: "Alias", build: func(_ string, o Options, p Properties) Message {
			return Alias{DistinctId: "user-1", Alias: "alias-1", Options: o, EventProperties: p}
		}},
		{name: "GroupIdentify", build: func(_ string, o Options, p Properties) Message {
			return GroupIdentify{Type: "company", Key: "acme", Options: o, EventProperties: p}
		}},
	}
	for _, event := range []string{"$identify", "$create_alias", "$merge_dangerously", "$groupidentify", "$set", "$set_once"} {
		emitters = append(emitters, emitter{name: "Capture " + event, capture: true, build: func(distinctID string, o Options, p Properties) Message {
			return Capture{DistinctId: distinctID, Event: event, Options: o, Properties: p}
		}})
	}

	optionFalse := NewOptions().Set(optionProcessPersonProfile, false)
	optionTrue := NewOptions().Set(optionProcessPersonProfile, true)
	legacyFalse := NewProperties().Set(propertyProcessPersonProfile, false)
	legacyTrue := NewProperties().Set(propertyProcessPersonProfile, true)
	tests := []struct {
		name              string
		defaultOptions    Options
		defaultProperties Properties
		contextOptions    Options
		contextProperties Properties
		options           Options
		properties        Properties
		// generatedID sends a Capture with no distinct ID, so the SDK generates a personless one.
		generatedID bool
		want        interface{}
	}{
		{name: "nothing set and no layer", want: true},
		{name: "default option false", defaultOptions: optionFalse, want: true},
		{name: "default legacy property false", defaultProperties: legacyFalse, want: true},
		{name: "context option false", contextOptions: optionFalse, want: true},
		{name: "context legacy property false", contextProperties: legacyFalse, want: true},
		{name: "caller option false beats layered true", defaultOptions: optionTrue, contextOptions: optionTrue, options: optionFalse, want: false},
		{name: "caller option true beats layered false", defaultOptions: optionFalse, contextOptions: optionFalse, options: optionTrue, want: true},
		{name: "caller legacy false with no layer", properties: legacyFalse, want: false},
		{name: "caller legacy false beats layered true", defaultOptions: optionTrue, contextOptions: optionTrue, defaultProperties: legacyTrue, properties: legacyFalse, want: false},
		{name: "caller legacy true beats layered false", defaultOptions: optionFalse, contextOptions: optionFalse, defaultProperties: legacyFalse, properties: legacyTrue, want: true},
		{name: "caller option beats caller legacy", defaultOptions: optionTrue, options: optionFalse, properties: legacyTrue, want: false},
		{name: "non-boolean caller legacy is moved unchanged", properties: NewProperties().Set(propertyProcessPersonProfile, "yes"), want: "yes"},
		{name: "nil caller option is unset", defaultOptions: optionFalse, options: NewOptions().Set(optionProcessPersonProfile, nil), want: true},
		{name: "typed-nil caller option is unset", defaultOptions: optionFalse, options: NewOptions().Set(optionProcessPersonProfile, (*bool)(nil)), want: true},
		{name: "nil caller legacy is unset", defaultOptions: optionFalse, properties: NewProperties().Set(propertyProcessPersonProfile, nil), want: true},
		{name: "generated distinct ID keeps the personless default", generatedID: true, want: false},
		{name: "layered option reaches a generated distinct ID", generatedID: true, defaultOptions: NewOptions().Set(optionProcessPersonProfile, "on"), want: "on"},
		{name: "caller legacy true on a generated distinct ID is moved", generatedID: true, properties: legacyTrue, want: true},
	}
	for _, e := range emitters {
		for _, tt := range tests {
			if tt.generatedID && !e.capture {
				// Only Capture can generate a distinct ID.
				continue
			}
			t.Run(e.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				body, server := mockServer()
				defer server.Close()

				seen := make(chan Message, 1)
				client, err := NewWithConfig("test-key", Config{
					Endpoint:               server.URL,
					BatchSize:              1,
					now:                    mockTime,
					DefaultEventOptions:    tt.defaultOptions,
					DefaultEventProperties: tt.defaultProperties,
					BeforeSend: func(msg Message) Message {
						seen <- msg
						return msg
					},
				})
				require.NoError(t, err)
				defer client.Close()

				distinctID := "user-1"
				if tt.generatedID {
					distinctID = ""
				}
				options, properties := cloneMap(tt.options), cloneMap(tt.properties)
				ctx := WithFreshRequestContext(context.Background(), RequestContext{Options: tt.contextOptions, Properties: tt.contextProperties})
				require.NoError(t, EnqueueWithContext(ctx, client, e.build(distinctID, options, properties)))

				hookMsg := awaitTestValue(t, seen)
				require.Equal(t, tt.want, messageOptions(hookMsg)[optionProcessPersonProfile], "BeforeSend sees the resolved option")
				require.NotContains(t, libEventProperties(hookMsg), propertyProcessPersonProfile, "BeforeSend sees only the option")
				event := readSingleBatchEvent(t, body)
				require.Equal(t, tt.want, requireOptions(t, event)[optionProcessPersonProfile])
				require.NotContains(t, requireProperties(t, event), propertyProcessPersonProfile)
				require.Equal(t, tt.options, options, "the caller's options are not written")
				require.Equal(t, tt.properties, properties, "the caller's properties are not written")
			})
		}
	}
}

// cloneMap returns a shallow copy of m, or nil for nil.
func cloneMap[M ~map[string]interface{}](m M) M {
	if m == nil {
		return nil
	}
	clone := make(M, len(m))
	for k, v := range m {
		clone[k] = v
	}
	return clone
}

func TestIdentifyStylePersonProfileBoundaries(t *testing.T) {
	tests := []struct {
		name           string
		defaultOptions Options
		beforeSend     BeforeSendFunc
		enqueue        func(Client) error
		want           interface{}
	}{
		{
			name: "BeforeSend can turn the default off",
			beforeSend: func(msg Message) Message {
				m := msg.(Identify)
				m.Options = NewOptions().Set(optionProcessPersonProfile, false)
				return m
			},
			enqueue: func(c Client) error { return c.Enqueue(Identify{DistinctId: "user-1"}) },
			want:    false,
		},
		{
			name:           "other events keep a layered false",
			defaultOptions: NewOptions().Set(optionProcessPersonProfile, false),
			enqueue:        func(c Client) error { return c.Enqueue(Capture{DistinctId: "user-1", Event: "order completed"}) },
			want:           false,
		},
		{
			name: "a BeforeSend rename to $identify gets no default",
			beforeSend: func(msg Message) Message {
				m := msg.(Capture)
				m.Event = "$identify"
				return m
			},
			enqueue: func(c Client) error { return c.Enqueue(Capture{DistinctId: "user-1", Event: "renamed"}) },
			want:    nil,
		},
		{
			name: "a BeforeSend rename away from $identify keeps the default",
			beforeSend: func(msg Message) Message {
				m := msg.(Capture)
				m.Event = "renamed"
				return m
			},
			enqueue: func(c Client) error { return c.Enqueue(Capture{DistinctId: "user-1", Event: "$identify"}) },
			want:    true,
		},
		{
			name:           "the AI lane takes the default too",
			defaultOptions: NewOptions().Set(optionProcessPersonProfile, false),
			enqueue:        func(c Client) error { return c.EnqueueAI(Capture{DistinctId: "user-1", Event: "$identify"}) },
			want:           true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, err := NewWithConfig("test-key", Config{
				Endpoint:            server.URL,
				BatchSize:           1,
				now:                 mockTime,
				DefaultEventOptions: tt.defaultOptions,
				BeforeSend:          tt.beforeSend,
			})
			require.NoError(t, err)
			defer client.Close()

			require.NoError(t, tt.enqueue(client))
			require.Equal(t, tt.want, requireOptions(t, readSingleBatchEvent(t, body))[optionProcessPersonProfile])
		})
	}
}

// TestLayeredLegacyPersonProfileUnderAnOption pins that BeforeSend never sees a
// layered legacy $process_person_profile next to the option on an
// identify-style event, so a hook that clears Options cannot bring back a
// layered false. Other events keep the property, as before.
func TestLayeredLegacyPersonProfileUnderAnOption(t *testing.T) {
	tests := []struct {
		name           string
		msg            Message
		clearOptions   bool
		wantHookLegacy interface{}
		want           interface{}
	}{
		{name: "identify hook sees only the option", msg: Identify{DistinctId: "user-1"}, wantHookLegacy: absentProperty{}, want: true},
		{name: "identify hook that clears options sends no false", msg: Identify{DistinctId: "user-1"}, clearOptions: true, wantHookLegacy: absentProperty{}, want: nil},
		{name: "group identify hook that clears options sends no false", msg: GroupIdentify{Type: "company", Key: "acme"}, clearOptions: true, wantHookLegacy: absentProperty{}, want: nil},
		{name: "identify-style capture hook that clears options sends no false", msg: Capture{DistinctId: "user-1", Event: "$set"}, clearOptions: true, wantHookLegacy: absentProperty{}, want: nil},
		{name: "other event hook sees the layered property", msg: Capture{DistinctId: "user-1", Event: "order completed"}, wantHookLegacy: false, want: true},
		{name: "other event hook that clears options sends the layered false", msg: Capture{DistinctId: "user-1", Event: "order completed"}, clearOptions: true, wantHookLegacy: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body, server := mockServer()
			defer server.Close()

			seenLegacy := make(chan interface{}, 1)
			client, err := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventOptions:    NewOptions().Set(optionProcessPersonProfile, true),
				DefaultEventProperties: NewProperties().Set(propertyProcessPersonProfile, false),
				BeforeSend: func(msg Message) Message {
					legacy, ok := libEventProperties(msg)[propertyProcessPersonProfile]
					if !ok {
						legacy = absentProperty{}
					}
					seenLegacy <- legacy
					if tt.clearOptions {
						return withMessageOptions(msg, nil)
					}
					return msg
				},
			})
			require.NoError(t, err)
			defer client.Close()

			ctx := WithFreshRequestContext(context.Background(), RequestContext{
				Properties: NewProperties().Set(propertyProcessPersonProfile, false),
			})
			require.NoError(t, EnqueueWithContext(ctx, client, tt.msg))

			require.Equal(t, tt.wantHookLegacy, awaitTestValue(t, seenLegacy))
			event := readSingleBatchEvent(t, body)
			require.Equal(t, tt.want, requireOptions(t, event)[optionProcessPersonProfile])
			require.NotContains(t, requireProperties(t, event), propertyProcessPersonProfile)
		})
	}
}

// withMessageOptions returns msg with its Options replaced.
func withMessageOptions(msg Message, options Options) Message {
	switch m := msg.(type) {
	case Capture:
		m.Options = options
		return m
	case Identify:
		m.Options = options
		return m
	case Alias:
		m.Options = options
		return m
	case GroupIdentify:
		m.Options = options
		return m
	case Exception:
		m.Options = options
		return m
	}
	panic(fmt.Sprintf("unexpected message type %T", msg))
}

func TestEventPropertyLayers(t *testing.T) {
	betaFlag := &FeatureFlagEvaluations{flags: map[string]evaluatedFlagRecord{"beta": {Key: "beta", Enabled: true}}}
	tests := []struct {
		name     string
		key      string
		flags    *FeatureFlagEvaluations
		event    Properties
		context  Properties
		defaults Properties
		want     interface{}
	}{
		{
			name:     "event property over context and default",
			event:    NewProperties().Set("service", "event"),
			context:  NewProperties().Set("service", "context"),
			defaults: NewProperties().Set("service", "default"),
			want:     "event",
		},
		{
			name:     "context property over default",
			context:  NewProperties().Set("service", "context"),
			defaults: NewProperties().Set("service", "default"),
			want:     "context",
		},
		{
			name:     "default fills a missing property",
			defaults: NewProperties().Set("service", "default"),
			want:     "default",
		},
		{
			name:     "nil event property blocks the default",
			event:    NewProperties().Set("service", nil),
			defaults: NewProperties().Set("service", "default"),
			want:     nil,
		},
		{
			name:    "context property over a generated flag property",
			key:     "$feature/beta",
			flags:   betaFlag,
			context: NewProperties().Set("$feature/beta", "context"),
			want:    "context",
		},
		{
			name:     "default over a generated flag property",
			key:      "$feature/beta",
			flags:    betaFlag,
			defaults: NewProperties().Set("$feature/beta", "default"),
			want:     "default",
		},
		{
			name:  "generated flag property fills a missing property",
			key:   "$feature/beta",
			flags: betaFlag,
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, _ := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventProperties: tt.defaults,
			})
			defer client.Close()

			key := tt.key
			if key == "" {
				key = "service"
			}
			ctx := WithFreshRequestContext(context.Background(), RequestContext{Properties: tt.context})
			require.NoError(t, EnqueueWithContext(ctx, client, Capture{DistinctId: "user-1", Event: "e", Properties: tt.event, Flags: tt.flags}))

			properties := requireProperties(t, readSingleBatchEvent(t, body))
			require.Contains(t, properties, key)
			require.Equal(t, tt.want, properties[key])
		})
	}
}

func TestNilRequestSessionBlocksDefaultSession(t *testing.T) {
	for _, msg := range []Message{
		Capture{DistinctId: "user-1", Event: "e"},
		Exception{DistinctId: "user-1", ExceptionList: []ExceptionItem{{Type: "Error", Value: "boom"}}},
	} {
		t.Run(fmt.Sprintf("%T", msg), func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, err := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventProperties: NewProperties().Set(propertySessionID, "default-session"),
			})
			require.NoError(t, err)
			defer client.Close()

			ctx := WithFreshRequestContext(context.Background(), RequestContext{
				SessionId:  "request-session",
				Properties: NewProperties().Set(propertySessionID, nil),
			})
			require.NoError(t, EnqueueWithContext(ctx, client, msg))

			event := readSingleBatchEvent(t, body)
			require.NotContains(t, event, "session_id")
			require.NotContains(t, requireProperties(t, event), propertySessionID)
		})
	}
}

func TestEnqueueWithContext_IdentityMessagesTakeContextPropertiesAndOptions(t *testing.T) {
	tests := []struct {
		name           string
		msg            Message
		wantDistinctID string
		wantSessionID  interface{}
	}{
		{
			name:           "identify",
			msg:            Identify{DistinctId: "user-1", EventProperties: NewProperties().Set("own", "event"), Options: NewOptions().Set("cookieless_mode", false)},
			wantDistinctID: "user-1",
			wantSessionID:  "ctx-session",
		},
		{
			name:           "alias",
			msg:            Alias{DistinctId: "user-1", Alias: "user-2", EventProperties: NewProperties().Set("own", "event"), Options: NewOptions().Set("cookieless_mode", false)},
			wantDistinctID: "user-1",
			wantSessionID:  "ctx-session",
		},
		{
			name:           "group identify takes the context id but no session",
			msg:            GroupIdentify{Type: "company", Key: "acme", EventProperties: NewProperties().Set("own", "event"), Options: NewOptions().Set("cookieless_mode", false)},
			wantDistinctID: "ctx-user",
			wantSessionID:  nil,
		},
		{
			name:           "group identify caller id wins over the context id",
			msg:            GroupIdentify{Type: "company", Key: "acme", DistinctId: "owner-1", EventProperties: NewProperties().Set("own", "event"), Options: NewOptions().Set("cookieless_mode", false)},
			wantDistinctID: "owner-1",
			wantSessionID:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			client, _ := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventProperties: NewProperties().Set("shared", "default").Set("default_only", "default"),
				DefaultEventOptions:    NewOptions().Set("process_person_profile", true).Set("product_tour_id", "tour"),
			})
			defer client.Close()

			ctx := WithFreshRequestContext(context.Background(), RequestContext{
				DistinctId: "ctx-user",
				SessionId:  "ctx-session",
				Properties: NewProperties().Set("shared", "context").Set("context_only", "context"),
				Options:    NewOptions().Set("process_person_profile", false).Set("cookieless_mode", true).Set("disable_skew_correction", true),
			})
			require.NoError(t, EnqueueWithContext(ctx, client, tt.msg))

			event := readSingleBatchEvent(t, body)
			require.Equal(t, tt.wantDistinctID, event["distinct_id"])
			require.Equal(t, tt.wantSessionID, event["session_id"])
			properties := requireProperties(t, event)
			require.Equal(t, "event", properties["own"])
			require.Equal(t, "context", properties["shared"])
			require.Equal(t, "context", properties["context_only"])
			require.Equal(t, "default", properties["default_only"])
			require.NotContains(t, properties, propertySessionID)
			// The identify-style process_person_profile default beats the context's false.
			require.Equal(t, map[string]interface{}{
				"cookieless_mode":         false,
				"disable_skew_correction": true,
				"process_person_profile":  true,
				"product_tour_id":         "tour",
			}, requireOptions(t, event))
		})
	}
}

func TestEnqueue_BlankDistinctIdIsMissing(t *testing.T) {
	blank := " \t "
	t.Run("group identify falls back to the group id", func(t *testing.T) {
		body, server := mockServer()
		defer server.Close()
		client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
		defer client.Close()

		require.NoError(t, client.Enqueue(GroupIdentify{Type: "company", Key: "acme", DistinctId: blank}))
		require.Equal(t, "$company_acme", readSingleBatchEvent(t, body)["distinct_id"])
	})
	t.Run("capture with a context takes the context id", func(t *testing.T) {
		body, server := mockServer()
		defer server.Close()
		client, _ := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
		defer client.Close()

		ctx := WithFreshRequestContext(context.Background(), RequestContext{DistinctId: "ctx-user"})
		require.NoError(t, EnqueueWithContext(ctx, client, Capture{Event: "e", DistinctId: blank}))
		require.Equal(t, "ctx-user", readSingleBatchEvent(t, body)["distinct_id"])
	})
	for name, msg := range map[string]Message{
		"capture without a context": Capture{Event: "e", DistinctId: blank},
		"identify":                  Identify{DistinctId: blank},
		"alias target":              Alias{DistinctId: "user-1", Alias: blank},
	} {
		t.Run(name+" is rejected", func(t *testing.T) {
			client, _ := NewWithConfig("test-key", Config{Transport: NoOpTransport()})
			defer client.Close()

			var fieldErr FieldError
			require.ErrorAs(t, client.Enqueue(msg), &fieldErr)
		})
	}
}
