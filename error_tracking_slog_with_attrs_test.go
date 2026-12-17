package posthog

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func newWithAttrsTestLogger(client *fakeEnqueueClient, opts ...SlogOption) *slog.Logger {
	return slog.New(NewSlogCaptureHandler(slog.NewJSONHandler(io.Discard, nil), client, opts...))
}

func capturedException(t *testing.T, client *fakeEnqueueClient, index int) Exception {
	t.Helper()
	require.Greater(t, len(client.enqueuedMsgs), index)
	exception, ok := client.enqueuedMsgs[index].(Exception)
	require.True(t, ok)
	return exception
}

func TestSlogCaptureHandler_WithAttrsReachCallbacks(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(_ context.Context, r slog.Record) string {
			var id string
			r.Attrs(func(a slog.Attr) bool {
				if a.Key == "user_id" {
					id = a.Value.String()
					return false
				}
				return true
			})
			return id
		}),
		WithPropertiesFn(SlogAttrsAsProperties),
	)

	logger.With("user_id", "user-1", "service", "payments").Error("payment failed", "attempt", 2)

	exception := capturedException(t, client, 0)
	require.Equal(t, "user-1", exception.DistinctId)
	require.Equal(t, "payments", exception.Properties["service"])
	require.Equal(t, "user-1", exception.Properties["user_id"])
	require.Equal(t, int64(2), exception.Properties["attempt"])
}

func TestSlogCaptureHandler_WithAttrsNestUnderOpenGroups(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	)

	logger.
		With("service", "payments").
		WithGroup("request").
		With("id", "req-1").
		With("method", "POST").
		WithGroup("").
		WithGroup("retry").
		With("max", 3).
		Error("payment failed", "attempt", 2)

	exception := capturedException(t, client, 0)
	require.Equal(t, "payments", exception.Properties["service"])
	require.Equal(t, Properties{
		"id":     "req-1",
		"method": "POST",
		"retry":  Properties{"max": int64(3)},
	}, exception.Properties["request"])
	// The attributes of the log call itself are kept as before.
	require.Equal(t, int64(2), exception.Properties["attempt"])
}

func TestSlogCaptureHandler_WithAttrsErrorIsExtracted(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithDescriptionExtractor(ErrorExtractor{ErrorKeys: []string{"err"}, Fallback: "no error"}),
	)

	logger.With("err", errors.New("connection refused")).Error("query failed")

	exception := capturedException(t, client, 0)
	require.Len(t, exception.ExceptionList, 1)
	require.Equal(t, "connection refused", exception.ExceptionList[0].Value)
}

func TestSlogCaptureHandler_WithAttrsDoNotLeakBetweenLoggers(t *testing.T) {
	client := &fakeEnqueueClient{}
	base := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	)
	parent := base.With("service", "payments").WithGroup("request")
	first := parent.With("id", "first")
	second := parent.With("id", "second")

	first.Error("first failed")
	second.Error("second failed")
	base.Error("base failed")

	require.Equal(t, Properties{"id": "first"}, capturedException(t, client, 0).Properties["request"])
	require.Equal(t, Properties{"id": "second"}, capturedException(t, client, 1).Properties["request"])
	baseProperties := capturedException(t, client, 2).Properties
	require.NotContains(t, baseProperties, "service")
	require.NotContains(t, baseProperties, "request")
}

func TestSlogCaptureHandler_CallSiteErrorWinsOverWithAttrs(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
	)

	logger.With("error", errors.New("outer")).Error("retry failed", "error", errors.New("call-site"))

	exception := capturedException(t, client, 0)
	require.Equal(t, "call-site", exception.ExceptionList[0].Value)
}

func TestSlogCaptureHandler_LatestWithAttrsWin(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	)

	logger.
		With("error", errors.New("first"), "stage", "first").
		With("error", errors.New("second"), "stage", "second").
		Error("retry failed")

	exception := capturedException(t, client, 0)
	require.Equal(t, "second", exception.ExceptionList[0].Value)
	require.Equal(t, "second", exception.Properties["stage"])
}

func TestSlogCaptureHandler_CallSitePropertiesWinOverWithAttrs(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	)

	logger.
		With("stage", "with", "service", "payments").
		WithGroup("request").
		With("id", "with", "method", "POST").
		Error("payment failed", "stage", "call-site", slog.Group("request", "id", "call-site"))

	exception := capturedException(t, client, 0)
	require.Equal(t, "call-site", exception.Properties["stage"])
	require.Equal(t, "payments", exception.Properties["service"])
	require.Equal(t, Properties{"id": "call-site", "method": "POST"}, exception.Properties["request"])
}

func TestSlogCaptureHandler_LoggedMapIsNotChanged(t *testing.T) {
	client := &fakeEnqueueClient{}
	logger := newWithAttrsTestLogger(client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	)
	meta := Properties{"a": 1}

	logger.Error("boom", "meta", meta, slog.Group("meta", "b", 2))
	logger.With("meta", meta).WithGroup("meta").Error("boom", "c", 3)

	require.Equal(t, Properties{"a": 1}, meta)
	require.Equal(t, Properties{"a": 1, "b": int64(2)}, capturedException(t, client, 0).Properties["meta"])
}

func TestSlogCaptureHandler_UnnamedGroupsFollowTheSamePriority(t *testing.T) {
	tests := map[string]struct {
		with     []any
		call     []any
		expected Properties
	}{
		"unnamed group in With": {
			with:     []any{slog.Group("", "stage", "with", "service", "payments")},
			call:     []any{"stage", "call-site"},
			expected: Properties{"stage": "call-site", "service": "payments"},
		},
		"unnamed group in the log call": {
			with:     []any{"stage", "with", "service", "payments"},
			call:     []any{slog.Group("", "stage", "call-site")},
			expected: Properties{"stage": "call-site", "service": "payments"},
		},
		"unnamed group inside a named group": {
			with:     []any{slog.Group("request", slog.Group("", "id", "with", "method", "POST"))},
			call:     []any{slog.Group("request", "id", "call-site")},
			expected: Properties{"request": Properties{"id": "call-site", "method": "POST"}},
		},
		"named group inside an unnamed group": {
			with:     []any{slog.Group("request", "id", "with", "method", "POST")},
			call:     []any{slog.Group("", slog.Group("request", "id", "call-site"))},
			expected: Properties{"request": Properties{"id": "call-site", "method": "POST"}},
		},
		"later unnamed group in With": {
			with:     []any{"stage", "first", slog.Group("", "stage", "second")},
			expected: Properties{"stage": "second"},
		},
		"empty group in the log call": {
			with:     []any{"stage", "with"},
			call:     []any{slog.Group("stage")},
			expected: Properties{"stage": "with"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client := &fakeEnqueueClient{}
			logger := newWithAttrsTestLogger(client,
				WithDistinctIDFn(func(context.Context, slog.Record) string { return "user" }),
				WithPropertiesFn(SlogAttrsAsProperties),
			)

			logger.With(tt.with...).Error("boom", tt.call...)

			// The handler adds its own level and source to every capture.
			expected := tt.expected.
				Set(propertyExceptionLevel, "error").
				Set(propertyExceptionSource, exceptionSourceSlog)
			require.Equal(t, expected, capturedException(t, client, 0).Properties)
		})
	}
}
