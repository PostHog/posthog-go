package posthog

import (
	"context"
	"encoding/json"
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

func TestClientBuiltDisabledSendsAfterEnable(t *testing.T) {
	client, requests := newDisableTestClient(t, Config{Disabled: true, BatchSize: 100, Interval: time.Hour})
	disabler, ok := client.(Disabler)
	require.True(t, ok)
	require.False(t, disabler.IsEnabled())
	require.ErrorIs(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Ignored Event"}), ErrSDKDisabled)
	require.NoError(t, client.Flush())
	require.Zero(t, requests.Load(), "a client built disabled sends nothing")

	disabler.Enable()
	require.True(t, disabler.IsEnabled())
	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Captured Event"}))
	require.NoError(t, client.Flush())
	require.Equal(t, int64(1), requests.Load())

	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Queued Event"}))
	disabler.Disable()
	require.NoError(t, client.Close())
	require.Equal(t, int64(2), requests.Load(), "Close delivers messages queued before Disable")
	disabler.Enable()
	require.False(t, disabler.IsEnabled())
}

func TestClientWithoutValidKeyStaysDisabledAfterEnable(t *testing.T) {
	for _, apiKey := range []string{"", " \n\t ", "phx_abc123"} {
		for _, disabled := range []bool{false, true} {
			client, err := NewWithConfig(apiKey, Config{Disabled: disabled, Logger: testLogger{}})
			require.NoError(t, err)

			disabler, ok := client.(Disabler)
			require.True(t, ok)
			disabler.Enable()
			require.False(t, disabler.IsEnabled())
			require.ErrorIs(t, client.Enqueue(Capture{DistinctId: "user-123", Event: "Ignored Event"}), ErrSDKDisabled)
		}
	}
}

func TestClientBuiltDisabledLoadsFlagDefinitionsOnceOnFirstEnable(t *testing.T) {
	cases := map[string]func(*Config) func() int{
		"secret key":       func(c *Config) func() int { c.SecretKey = "phs_test"; return nil },
		"personal api key": func(c *Config) func() int { c.PersonalApiKey = "phx_personal"; return nil },
		"definitions cache": func(c *Config) func() int {
			provider := &fakeFlagDefinitionCache{cached: json.RawMessage(cachedFlagDefinitions)}
			c.FlagDefinitionCacheProvider = provider
			return func() int {
				provider.mu.Lock()
				defer provider.mu.Unlock()
				return provider.getCalls
			}
		},
	}
	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			var definitionRequests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/flags/definitions" {
					definitionRequests.Add(1)
				}
				_, _ = w.Write([]byte(`{"flags": []}`))
			}))
			defer server.Close()

			config := Config{Endpoint: server.URL, Disabled: true, Logger: testLogger{}, DefaultFeatureFlagsPollingInterval: time.Hour}
			loads := configure(&config)
			if loads == nil {
				loads = func() int { return int(definitionRequests.Load()) }
			}
			client, err := NewWithConfig("test-api-key", config)
			require.NoError(t, err)
			defer client.Close()

			time.Sleep(50 * time.Millisecond)
			require.Zero(t, loads(), "a client built disabled loads no flag definitions")

			disabler := client.(Disabler)
			disabler.Enable()
			require.Eventually(t, func() bool { return loads() == 1 }, time.Second, time.Millisecond)
			disabler.Disable()
			disabler.Enable()
			time.Sleep(50 * time.Millisecond)
			require.Equal(t, 1, loads(), "flag definitions load once across Enable calls")
		})
	}
}

func TestClientBuiltDisabledClosesWithoutEnable(t *testing.T) {
	provider := &fakeFlagDefinitionCache{}
	client, err := NewWithConfig("test-api-key", Config{
		Disabled:                    true,
		SecretKey:                   "phs_test",
		FlagDefinitionCacheProvider: provider,
		Logger:                      testLogger{},
	})
	require.NoError(t, err)

	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Close blocked on a client that never started")
	}
	require.Equal(t, 1, provider.shutdownCalls)
	require.ErrorIs(t, client.Close(), ErrClosed)

	client.(Disabler).Enable()
	require.False(t, client.(Disabler).IsEnabled())
	_, err = client.GetFeatureFlag(FeatureFlagPayload{Key: "flag", DistinctId: "user-123"})
	require.ErrorIs(t, err, ErrSDKDisabled)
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
		Endpoint:                       server.URL,
		SecretKey:                      "phs_test",
		Logger:                         testLogger{},
		NextFeatureFlagsPollingTick:    func() time.Duration { return 5 * time.Millisecond },
		minFeatureFlagsPollingInterval: time.Millisecond,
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
		Endpoint:                       server.URL,
		SecretKey:                      "phs_test",
		Logger:                         testLogger{},
		NextFeatureFlagsPollingTick:    func() time.Duration { return time.Duration(tick.Load()) },
		minFeatureFlagsPollingInterval: time.Millisecond,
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
