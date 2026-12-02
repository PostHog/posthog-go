package posthog

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type slogPropertyValuer struct{ value slog.Value }

func (v slogPropertyValuer) LogValue() slog.Value { return v.value }

func TestSlogAttrsAsProperties_StructuredValues(t *testing.T) {
	tests := []struct {
		name  string
		attrs []slog.Attr
		want  Properties
	}{
		{
			name:  "scalars",
			attrs: []slog.Attr{slog.String("name", "worker"), slog.Int("attempt", 0), slog.Bool("retry", false), slog.String("", "empty key")},
			want:  Properties{"name": "worker", "attempt": int64(0), "retry": false, "": "empty key"},
		},
		{
			name:  "nested groups",
			attrs: []slog.Attr{slog.Group("job", slog.String("queue", "default"), slog.Group("result", slog.Bool("ok", false)))},
			want:  Properties{"job": Properties{"queue": "default", "result": Properties{"ok": false}}},
		},
		{
			name:  "resolved values",
			attrs: []slog.Attr{slog.Any("state", slogPropertyValuer{slog.StringValue("retrying")})},
			want:  Properties{"state": "retrying"},
		},
		{
			name:  "resolved groups and nested values",
			attrs: []slog.Attr{slog.Any("job", slogPropertyValuer{slog.GroupValue(slog.Any("state", slogPropertyValuer{slog.StringValue("retrying")}))})},
			want:  Properties{"job": Properties{"state": "retrying"}},
		},
		{
			name:  "inline groups",
			attrs: []slog.Attr{slog.Group("", slog.String("queue", "default"), slog.Group("", slog.Int("attempt", 2)))},
			want:  Properties{"queue": "default", "attempt": int64(2)},
		},
		{
			name:  "empty attributes and groups",
			attrs: []slog.Attr{{}, slog.Any("empty", slogPropertyValuer{slog.GroupValue()}), slog.Group("job", slog.Attr{})},
			want:  Properties{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := createLogRecord(slog.LevelError, "job failed", tt.attrs...)
			got := SlogAttrsAsProperties(context.Background(), record)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSlogAttrsAsProperties_DeliversStructuredValues(t *testing.T) {
	received := make(chan map[string]interface{}, 1)
	server := NewMockServerBuilder().WithCaptureHandler(func(body []byte) (int, string) {
		var envelope struct {
			Batch []map[string]interface{} `json:"batch"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Error(err)
			return 400, "{}"
		}
		if len(envelope.Batch) != 1 {
			t.Errorf("got %d events, want 1", len(envelope.Batch))
			return 400, "{}"
		}
		received <- envelope.Batch[0]
		return 200, allOkResultsBody(body)
	}).Build()
	defer server.Close()
	client, err := NewWithConfig("phc_test", Config{Endpoint: server.URL, Interval: time.Hour, Logger: quietTestLogger{t}})
	require.NoError(t, err)
	defer client.Close()
	logger := slog.New(NewSlogCaptureHandler(slog.NewJSONHandler(io.Discard, nil), client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "slog-user" }),
		WithPropertiesFn(SlogAttrsAsProperties),
	))
	logger.Error("job failed", slog.Group("job", slog.String("queue", "default"), slog.Int("attempt", 2)),
		slog.Any("state", slogPropertyValuer{slog.StringValue("retrying")}))
	require.NoError(t, client.Flush())
	select {
	case event := <-received:
		require.Equal(t, "$exception", event["event"])
		require.Equal(t, "slog-user", event["distinct_id"])
		properties := event["properties"].(map[string]interface{})
		require.Equal(t, map[string]interface{}{"queue": "default", "attempt": float64(2)}, properties["job"])
		require.Equal(t, "retrying", properties["state"])
		require.NotEmpty(t, properties["$exception_list"])
	case <-time.After(5 * time.Second):
		t.Fatal("no exception received")
	}
}
