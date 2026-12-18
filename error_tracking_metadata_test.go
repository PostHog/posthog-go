package posthog

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func linkage(t *testing.T, item ExceptionItem) (int, *int) {
	t.Helper()
	require.NotNil(t, item.Mechanism)
	require.NotNil(t, item.Mechanism.ExceptionId)
	return *item.Mechanism.ExceptionId, item.Mechanism.ParentId
}

func TestLinkExceptionList_SingleEntryIsLinkageOnly(t *testing.T) {
	linked := linkExceptionList([]ExceptionItem{{Type: "E", Value: "v"}})

	require.Equal(t, &ExceptionMechanism{ExceptionId: Ptr(0)}, linked[0].Mechanism)
}

func TestLinkExceptionList_UnlinkedListBecomesAChain(t *testing.T) {
	linked := linkExceptionList([]ExceptionItem{
		{Type: "Outer", Value: "a"},
		{Type: "Middle", Value: "b", Mechanism: &ExceptionMechanism{Source: "cause"}},
		{Type: "Root", Value: "c", Mechanism: &ExceptionMechanism{Type: "custom", Handled: Ptr(false)}},
	})

	id, parent := linkage(t, linked[0])
	require.Equal(t, 0, id)
	require.Nil(t, parent)
	require.Empty(t, linked[0].Mechanism.Type, "the outermost type is the capture boundary's to set")

	id, parent = linkage(t, linked[1])
	require.Equal(t, 1, id)
	require.Equal(t, Ptr(0), parent)
	require.Equal(t, "chained", linked[1].Mechanism.Type)
	require.Equal(t, "cause", linked[1].Mechanism.Source)

	id, parent = linkage(t, linked[2])
	require.Equal(t, 2, id)
	require.Equal(t, Ptr(1), parent)
	require.Equal(t, "chained", linked[2].Mechanism.Type, "a nested entry is always chained")
	require.Equal(t, Ptr(false), linked[2].Mechanism.Handled)
	require.Nil(t, linked[2].Mechanism.Synthetic, "unknown synthetic state stays absent")
}

func TestLinkExceptionList_KeepsAValidSuppliedTree(t *testing.T) {
	// An aggregate with two members, the second wrapping a cause.
	items := []ExceptionItem{
		{Type: "Aggregate", Value: "a", Mechanism: &ExceptionMechanism{Type: "generic", Handled: Ptr(true), ExceptionId: Ptr(0)}},
		{Type: "First", Value: "b", Mechanism: &ExceptionMechanism{Type: "chained", Source: "member", ExceptionId: Ptr(1), ParentId: Ptr(0)}},
		{Type: "Second", Value: "c", Mechanism: &ExceptionMechanism{Type: "chained", Source: "member", Synthetic: Ptr(false), ExceptionId: Ptr(5), ParentId: Ptr(0)}},
		{Type: "Cause", Value: "d", Mechanism: &ExceptionMechanism{Type: "chained", Source: "cause", ExceptionId: Ptr(9), ParentId: Ptr(5)}},
	}

	linked := linkExceptionList(items)

	for i := range items {
		require.Equal(t, items[i].Mechanism, linked[i].Mechanism, "entry %d", i)
	}
}

func TestLinkExceptionList_RebuildsAnInvalidSuppliedTree(t *testing.T) {
	tests := map[string][]ExceptionItem{
		"first entry is not 0": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(3)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(4), ParentId: Ptr(3)}},
		},
		"duplicate id": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0), ParentId: Ptr(0)}},
		},
		"negative id": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(-1), ParentId: Ptr(0)}},
		},
		"parent is a later entry": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(1), ParentId: Ptr(2)}},
			{Type: "C", Value: "c", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(2), ParentId: Ptr(0)}},
		},
		"later entry without a mechanism": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b"},
		},
		"later entry without an id": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ParentId: Ptr(0)}},
		},
		"negative parent": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(1), ParentId: Ptr(-1)}},
		},
		"missing parent": {
			{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
			{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(1), Source: "unwrap"}},
		},
	}

	for name, items := range tests {
		t.Run(name, func(t *testing.T) {
			linked := linkExceptionList(items)
			for i := range linked {
				id, parent := linkage(t, linked[i])
				require.Equal(t, i, id)
				if i == 0 {
					require.Nil(t, parent)
				} else {
					require.Equal(t, Ptr(i-1), parent)
				}
			}
		})
	}

	linked := linkExceptionList(tests["missing parent"])
	require.Equal(t, "unwrap", linked[1].Mechanism.Source, "other fields survive the rebuild")
}

func TestLinkExceptionList_DropsParentAndSourceFromTheFirstEntry(t *testing.T) {
	linked := linkExceptionList([]ExceptionItem{{
		Type:      "A",
		Value:     "a",
		Mechanism: &ExceptionMechanism{Type: "generic", Source: "cause", ExceptionId: Ptr(0), ParentId: Ptr(0)},
	}})

	require.Equal(t, &ExceptionMechanism{Type: "generic", ExceptionId: Ptr(0)}, linked[0].Mechanism)
}

func TestLinkExceptionList_DoesNotChangeTheCallersList(t *testing.T) {
	supplied := &ExceptionMechanism{Handled: Ptr(true)}
	items := []ExceptionItem{
		{Type: "A", Value: "a"},
		{Type: "B", Value: "b", Mechanism: supplied},
	}

	linkExceptionList(items)

	require.Nil(t, items[0].Mechanism)
	require.Same(t, supplied, items[1].Mechanism)
	require.Equal(t, &ExceptionMechanism{Handled: Ptr(true)}, supplied)
}

func TestSlogExceptionLevel(t *testing.T) {
	tests := map[slog.Level]string{
		slog.LevelDebug - 4: "debug",
		slog.LevelDebug:     "debug",
		slog.LevelInfo:      "info",
		slog.LevelInfo + 2:  "info",
		slog.LevelWarn:      "warning",
		slog.LevelError:     "error",
		slog.LevelError + 4: "error",
	}
	for level, expected := range tests {
		require.Equal(t, expected, slogExceptionLevel(level), level.String())
	}
}

// enqueueAndReadException sends msg through a real client and returns the
// wire properties and the first $exception_list entry's mechanism.
func enqueueAndReadException(t *testing.T, msg Exception) (map[string]interface{}, map[string]interface{}) {
	t.Helper()
	body, server := mockServer()
	defer server.Close()
	client, err := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	require.NoError(t, err)
	defer client.Close()

	require.NoError(t, client.Enqueue(msg))
	properties := requireProperties(t, readSingleBatchEvent(t, body))
	return properties, firstExceptionMechanism(t, properties)
}

func firstExceptionMechanism(t *testing.T, properties map[string]interface{}) map[string]interface{} {
	t.Helper()
	list, ok := properties["$exception_list"].([]interface{})
	require.True(t, ok)
	require.NotEmpty(t, list)
	entry, ok := list[0].(map[string]interface{})
	require.True(t, ok)
	mechanism, ok := entry["mechanism"].(map[string]interface{})
	require.True(t, ok)
	return mechanism
}

func TestNewDefaultException_SendsManualCaptureMetadata(t *testing.T) {
	properties, mechanism := enqueueAndReadException(t,
		NewDefaultException(time.Now(), "user-1", "work_failed", "boom"))

	require.Equal(t, "error", properties["$exception_level"])
	require.NotContains(t, properties, "$exception_source")
	require.Equal(t, map[string]interface{}{
		"type":         "generic",
		"handled":      true,
		"synthetic":    true,
		"exception_id": float64(0),
	}, mechanism)
}

func TestEnqueue_ExceptionWithoutMetadataGetsOnlyLinkage(t *testing.T) {
	properties, mechanism := enqueueAndReadException(t, Exception{
		DistinctId: "user-1",
		ExceptionList: []ExceptionItem{
			{Type: "Outer", Value: "a"},
			{Type: "Inner", Value: "b"},
		},
	})

	require.NotContains(t, properties, "$exception_level")
	require.NotContains(t, properties, "$exception_source")
	require.Equal(t, map[string]interface{}{"exception_id": float64(0)}, mechanism)
	inner := properties["$exception_list"].([]interface{})[1].(map[string]interface{})
	require.Equal(t, map[string]interface{}{
		"type":         "chained",
		"exception_id": float64(1),
		"parent_id":    float64(0),
	}, inner["mechanism"])
}

type exceptionCallback chan APIMessage

func (c exceptionCallback) Success(msg APIMessage)          { c <- msg }
func (c exceptionCallback) Failure(msg APIMessage, _ error) { c <- msg }

func TestEnqueue_ExceptionCallbackMessageCarriesLinkage(t *testing.T) {
	_, server := mockServer()
	defer server.Close()
	callback := make(exceptionCallback, 1)
	client, err := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, Callback: callback})
	require.NoError(t, err)
	defer client.Close()

	supplied := &ExceptionMechanism{Handled: Ptr(true)}
	list := []ExceptionItem{
		{Type: "Outer", Value: "a", Mechanism: supplied},
		{Type: "Inner", Value: "b"},
	}
	require.NoError(t, client.Enqueue(Exception{DistinctId: "user-1", ExceptionList: list}))

	var apiMessage APIMessage
	select {
	case apiMessage = <-callback:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for the callback")
	}
	sent := apiMessage.(ExceptionInApi).Properties.ExceptionList
	require.Equal(t, &ExceptionMechanism{Handled: Ptr(true), ExceptionId: Ptr(0)}, sent[0].Mechanism)
	require.Equal(t, &ExceptionMechanism{Type: "chained", ExceptionId: Ptr(1), ParentId: Ptr(0)}, sent[1].Mechanism)
	require.Same(t, supplied, list[0].Mechanism)
	require.Equal(t, &ExceptionMechanism{Handled: Ptr(true)}, supplied)
	require.Nil(t, list[1].Mechanism)
}

func TestLinkExceptionList_ValidTreeGetsChainedTypeWhenUnset(t *testing.T) {
	linked := linkExceptionList([]ExceptionItem{
		{Type: "A", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
		{Type: "B", Value: "b", Mechanism: &ExceptionMechanism{Source: "member", ExceptionId: Ptr(4), ParentId: Ptr(0)}},
	})

	require.Equal(t, &ExceptionMechanism{Type: "chained", Source: "member", ExceptionId: Ptr(4), ParentId: Ptr(0)}, linked[1].Mechanism)
}

func TestLinkExceptionList_RebuildDropsSourceWhenTheParentChanges(t *testing.T) {
	linked := linkExceptionList([]ExceptionItem{
		{Type: "Agg", Value: "a", Mechanism: &ExceptionMechanism{ExceptionId: Ptr(0)}},
		{Type: "M1", Value: "b", Mechanism: &ExceptionMechanism{Source: "member", ExceptionId: Ptr(1), ParentId: Ptr(0)}},
		{Type: "M2", Value: "c", Mechanism: &ExceptionMechanism{Source: "member", ExceptionId: Ptr(1), ParentId: Ptr(0)}},
	})

	require.Equal(t, "member", linked[1].Mechanism.Source)
	require.Equal(t, &ExceptionMechanism{Type: "chained", ExceptionId: Ptr(2), ParentId: Ptr(1)}, linked[2].Mechanism)
}

func treeEntry(name string, id, parent int) ExceptionItem {
	mechanism := &ExceptionMechanism{ExceptionId: Ptr(id)}
	if id != 0 {
		mechanism.ParentId = Ptr(parent)
	}
	return ExceptionItem{Type: name, Value: name, Mechanism: mechanism}
}

func exceptionTypes(items []ExceptionItem) []string {
	types := make([]string, len(items))
	for i, item := range items {
		types[i] = item.Type
	}
	return types
}

func TestLinkExceptionList_SendsAValidTreeDepthFirst(t *testing.T) {
	// Parent before child, but breadth first.
	linked := linkExceptionList([]ExceptionItem{
		treeEntry("root", 0, 0),
		treeEntry("a", 1, 0),
		treeEntry("b", 2, 0),
		treeEntry("a1", 3, 1),
		treeEntry("b1", 4, 2),
		treeEntry("a2", 5, 1),
	})

	require.Equal(t, []string{"root", "a", "a1", "a2", "b", "b1"}, exceptionTypes(linked))
	require.Equal(t, Ptr(1), linked[2].Mechanism.ParentId)
	require.Equal(t, Ptr(3), linked[2].Mechanism.ExceptionId)
}

func TestLinkExceptionList_CapKeepsTheFirstEntriesDepthFirst(t *testing.T) {
	// The root has 49 children; the first child's own child comes last in the list.
	items := []ExceptionItem{treeEntry("root", 0, 0)}
	for i := 1; i <= 49; i++ {
		items = append(items, treeEntry("child", i, 0))
	}
	items = append(items, treeEntry("grandchild", 50, 1))

	linked := linkExceptionList(items)

	require.Len(t, linked, 50)
	require.Equal(t, "grandchild", linked[2].Type)
	// root, child 1, grandchild, children 2 to 48: child 49 is the one dropped.
	require.Equal(t, Ptr(48), linked[49].Mechanism.ExceptionId)
}

func TestLinkExceptionList_InvalidEntryPastTheCapStillRebuilds(t *testing.T) {
	items := []ExceptionItem{treeEntry("root", 0, 0)}
	for i := 1; i < 50; i++ {
		items = append(items, treeEntry("e", i*10, (i-1)*10))
	}
	items = append(items, ExceptionItem{Type: "bad", Value: "v"})

	linked := linkExceptionList(items)

	require.Len(t, linked, 50)
	id, parent := linkage(t, linked[49])
	require.Equal(t, 49, id)
	require.Equal(t, Ptr(48), parent)
}

func TestLinkExceptionList_KeepsTheFirstFiftyEntries(t *testing.T) {
	items := make([]ExceptionItem, 60)
	for i := range items {
		items[i] = ExceptionItem{Type: "E", Value: "v"}
	}

	linked := linkExceptionList(items)

	require.Len(t, linked, 50)
	id, parent := linkage(t, linked[49])
	require.Equal(t, 49, id)
	require.Equal(t, Ptr(48), parent)
	require.Len(t, items, 60)
}

func TestSlogCaptureHandler_LowLevelsAndNilProperties(t *testing.T) {
	client := &fakeEnqueueClient{}
	handler := NewSlogCaptureHandler(&fakeNextSlogHandler{}, client,
		WithMinCaptureLevel(slog.LevelDebug),
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user-1" }),
		WithPropertiesFn(func(context.Context, slog.Record) Properties { return nil }),
	)

	logger := slog.New(handler)
	logger.Debug("cache miss")
	logger.Info("retrying")

	require.Len(t, client.enqueuedMsgs, 2)
	for i, level := range []string{"debug", "info"} {
		ex := client.enqueuedMsgs[i].(Exception)
		require.Equal(t, Properties{"$exception_level": level, "$exception_source": "go.slog"}, ex.Properties)
	}
}

func TestCapturePanic_FallbackStackIsSynthetic(t *testing.T) {
	client := &fakeEnqueueClient{}

	capturePanic(context.Background(), client, "boom", http.StatusInternalServerError, []byte("not a panic stack"))

	require.Len(t, client.enqueuedMsgs, 1)
	ex := client.enqueuedMsgs[0].(Exception)
	require.Equal(t, &ExceptionMechanism{Type: "middleware", Handled: Ptr(false), Synthetic: Ptr(true)}, ex.ExceptionList[0].Mechanism)
}

func TestSlogCaptureHandler_SendsLoggerMetadata(t *testing.T) {
	userProperties := Properties{
		"request_id":        "r-1",
		"$exception_source": "user-value",
		"$exception_level":  "fatal",
	}
	client := &fakeEnqueueClient{}
	handler := NewSlogCaptureHandler(&fakeNextSlogHandler{}, client,
		WithDistinctIDFn(func(context.Context, slog.Record) string { return "user-1" }),
		WithPropertiesFn(func(context.Context, slog.Record) Properties { return userProperties }),
	)

	logger := slog.New(handler)
	logger.Warn("disk almost full")
	logger.Error("disk full")

	require.Len(t, client.enqueuedMsgs, 2)
	for i, level := range []string{"warning", "error"} {
		ex := client.enqueuedMsgs[i].(Exception)
		require.Equal(t, level, ex.Properties["$exception_level"])
		require.Equal(t, "go.slog", ex.Properties["$exception_source"])
		require.Equal(t, "r-1", ex.Properties["request_id"])
		require.Equal(t, &ExceptionMechanism{Type: "logger", Handled: Ptr(true), Synthetic: Ptr(true)}, ex.ExceptionList[0].Mechanism)
	}
	require.Equal(t, Properties{
		"request_id":        "r-1",
		"$exception_source": "user-value",
		"$exception_level":  "fatal",
	}, userProperties, "the configured properties map is not changed")
}

func TestRequestContextMiddleware_PanicSendsMiddlewareMetadata(t *testing.T) {
	body, server := mockServer()
	defer server.Close()
	client, err := NewWithConfig("test-key", Config{Endpoint: server.URL, BatchSize: 1, now: mockTime})
	require.NoError(t, err)
	defer client.Close()

	handler := NewRequestContextMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(errors.New("boom"))
	}), WithCapturePanics(client))
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	req.Header.Set(HeaderPostHogDistinctID, "user-1")
	require.Panics(t, func() { handler.ServeHTTP(httptest.NewRecorder(), req) })

	properties := requireProperties(t, readSingleBatchEvent(t, body))
	require.Equal(t, "error", properties["$exception_level"])
	require.Equal(t, "go.http_recover_middleware", properties["$exception_source"])
	require.Equal(t, map[string]interface{}{
		"type":         "middleware",
		"handled":      false,
		"synthetic":    false,
		"exception_id": float64(0),
	}, firstExceptionMechanism(t, properties))
}
