package posthog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newDisableTestClient(t *testing.T, config Config) (Client, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if serveCaptureOK(w, r) {
			return
		}
		_, _ = w.Write([]byte(`{"featureFlags": {"flag": true}}`))
	}))
	t.Cleanup(server.Close)

	config.Endpoint = server.URL
	config.Logger = testLogger{}
	config.now = mockTime
	client, err := NewWithConfig("test-api-key", config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client, &requests
}

func TestClientStartsEnabled(t *testing.T) {
	client, requests := newDisableTestClient(t, Config{BatchSize: 1})
	disabler, ok := client.(Disabler)
	require.True(t, ok)
	require.True(t, disabler.IsEnabled())

	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Captured Event"}))
	require.NoError(t, client.Flush())
	require.Equal(t, int64(1), requests.Load())
}

func TestDisableStopsCaptureAndFlags(t *testing.T) {
	client, requests := newDisableTestClient(t, Config{BatchSize: 1})
	disabler := client.(Disabler)
	disabler.Disable()
	require.False(t, disabler.IsEnabled())

	require.ErrorIs(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Ignored Event"}), ErrSDKDisabled)
	require.ErrorIs(t, client.Enqueue(Identify{DistinctId: "user-123"}), ErrSDKDisabled)
	require.ErrorIs(t, client.EnqueueAI(Capture{DistinctId: "user-123", Event: "$ai_generation"}), ErrSDKDisabled)
	require.ErrorIs(t, EnqueueWithContext(context.Background(), client, Capture{DistinctId: "user-123", Event: "Ignored Event"}), ErrSDKDisabled)
	// Validation is skipped, as on a client built disabled.
	require.ErrorIs(t, client.Enqueue(Capture{DistinctId: "user-123"}), ErrSDKDisabled)

	flag := FeatureFlagPayload{Key: "flag", DistinctId: "user-123"}
	value, err := client.GetFeatureFlag(flag)
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Equal(t, false, value)
	value, err = client.IsFeatureEnabled(flag)
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Equal(t, false, value)
	result, err := client.GetFeatureFlagResult(flag)
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.False(t, result.Enabled)
	payload, err := client.GetFeatureFlagPayload(flag)
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, payload)
	all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, all)
	evaluations, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, evaluations.Keys())
	_, err = client.GetRemoteConfigPayload("flag")
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.ErrorIs(t, client.ReloadFeatureFlags(), ErrSDKDisabled)

	_, err = client.Emails().Send(context.Background(), &TemplateEmail{To: "user@example.com", TemplateID: testTemplateID})
	require.Equal(t, "client_disabled", requireEmailError(t, err).Code)
	require.ErrorIs(t, err, ErrSDKDisabled)

	require.NoError(t, client.Flush())
	require.Equal(t, int64(0), requests.Load(), "a disabled client sends nothing")
}

func TestEnableResumesCaptureAndFlags(t *testing.T) {
	client, requests := newDisableTestClient(t, Config{BatchSize: 1})
	disabler := client.(Disabler)
	disabler.Disable()
	disabler.Enable()
	require.True(t, disabler.IsEnabled())

	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Captured Event"}))
	require.NoError(t, client.Flush())
	require.Equal(t, int64(1), requests.Load())

	value, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "flag", DistinctId: "user-123", SendFeatureFlagEvents: Ptr(false)})
	require.NoError(t, err)
	require.Equal(t, true, value)
}

func TestDisableKeepsQueuedEventsDeliverable(t *testing.T) {
	client, requests := newDisableTestClient(t, Config{BatchSize: 100, Interval: time.Hour})

	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Accepted Event"}))
	client.(Disabler).Disable()
	require.NoError(t, client.Flush())

	require.Equal(t, int64(1), requests.Load(), "Disable stops new data, not data already queued")
}

func TestClientBuiltDisabledStaysDisabled(t *testing.T) {
	client, err := NewWithConfig("test-api-key", Config{Disabled: true})
	require.NoError(t, err)

	disabler, ok := client.(Disabler)
	require.True(t, ok)
	require.False(t, disabler.IsEnabled())

	disabler.Enable()
	require.False(t, disabler.IsEnabled())
	require.ErrorIs(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Ignored Event"}), ErrSDKDisabled)
}

func TestDisablePausesFlagDefinitionPolling(t *testing.T) {
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flags/definitions" {
			polls.Add(1)
		}
		_, _ = w.Write([]byte(`{"flags": []}`))
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                    server.URL,
		SecretKey:                   "phs_test",
		Logger:                      testLogger{},
		NextFeatureFlagsPollingTick: func() time.Duration { return 5 * time.Millisecond },
	})
	require.NoError(t, err)
	defer client.Close()
	require.Eventually(t, func() bool { return polls.Load() > 0 }, time.Second, time.Millisecond)

	client.(Disabler).Disable()
	// Let a poll that started before Disable finish.
	time.Sleep(50 * time.Millisecond)
	paused := polls.Load()
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, paused, polls.Load(), "a disabled client does not poll flag definitions")

	client.(Disabler).Enable()
	require.Eventually(t, func() bool { return polls.Load() > paused }, time.Second, time.Millisecond)
}

func TestDisabledSnapshotReadKeepsExposureForAfterEnable(t *testing.T) {
	var flagCalled atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, capturePath) {
			body, _ := io.ReadAll(r.Body)
			flagCalled.Add(int64(strings.Count(string(body), `"$feature_flag_called"`)))
			writeCaptureOK(w, body)
			return
		}
		_, _ = w.Write([]byte(`{"featureFlags": {"flag": true}}`))
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{Endpoint: server.URL, BatchSize: 1, Logger: testLogger{}})
	require.NoError(t, err)
	defer client.Close()

	snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123"})
	require.NoError(t, err)

	client.(Disabler).Disable()
	require.True(t, snapshot.IsEnabled("flag"))
	client.(Disabler).Enable()
	require.True(t, snapshot.IsEnabled("flag"))
	require.NoError(t, client.Flush())

	require.Equal(t, int64(1), flagCalled.Load(), "the read after Enable reports the exposure")
}

func TestDisabledEnqueueAIDoesNotStartTheAILane(t *testing.T) {
	c, _ := newDisableTestClient(t, Config{})
	c.(Disabler).Disable()

	require.ErrorIs(t, c.EnqueueAI(Capture{DistinctId: "user-123", Event: "$ai_generation"}), ErrSDKDisabled)
	require.Nil(t, c.(*client).ai.Load())
}

func TestEnableReloadsFlagDefinitionsWhenAPollWasSkipped(t *testing.T) {
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flags/definitions" {
			polls.Add(1)
		}
		_, _ = w.Write([]byte(`{"flags": []}`))
	}))
	defer server.Close()

	var tick atomic.Int64
	tick.Store(int64(5 * time.Millisecond))
	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                    server.URL,
		SecretKey:                   "phs_test",
		Logger:                      testLogger{},
		NextFeatureFlagsPollingTick: func() time.Duration { return time.Duration(tick.Load()) },
	})
	require.NoError(t, err)
	defer client.Close()
	require.Eventually(t, func() bool { return polls.Load() > 0 }, time.Second, time.Millisecond)

	client.(Disabler).Disable()
	// Let ticks be skipped while disabled, then push the next tick far away.
	time.Sleep(50 * time.Millisecond)
	tick.Store(int64(time.Hour))
	time.Sleep(50 * time.Millisecond)
	paused := polls.Load()

	client.(Disabler).Enable()
	require.Eventually(t, func() bool { return polls.Load() > paused }, time.Second, time.Millisecond,
		"Enable reloads definitions when a poll was skipped")

	// With no skipped poll, a Disable/Enable cycle does not fetch.
	reloaded := polls.Load()
	client.(Disabler).Disable()
	client.(Disabler).Enable()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, reloaded, polls.Load())
}
