package posthog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFeatureFlagsPollingIntervalDefaultsTo30Seconds(t *testing.T) {
	require.Equal(t, 30*time.Second, DefaultFeatureFlagsPollingInterval)

	logger := &recordingLogger{}
	c := makeConfig(Config{Logger: logger})
	require.Equal(t, 30*time.Second, c.DefaultFeatureFlagsPollingInterval)
	require.Equal(t, 30*time.Second, c.featureFlagsPollTick()())
	require.Empty(t, logger.warnings())
}

func TestFeatureFlagsPollingIntervalBelowMinimumIsRaisedWithWarning(t *testing.T) {
	for _, interval := range []time.Duration{time.Nanosecond, time.Second, 4999 * time.Millisecond} {
		logger := &recordingLogger{}
		c := makeConfig(Config{Logger: logger, DefaultFeatureFlagsPollingInterval: interval})
		require.Equal(t, 5*time.Second, c.DefaultFeatureFlagsPollingInterval)
		require.Equal(t, 5*time.Second, c.featureFlagsPollTick()())
		warnings := logger.warnings()
		require.Len(t, warnings, 1)
		require.Contains(t, warnings[0], "raised to 5s")
	}

	logger := &recordingLogger{}
	c := makeConfig(Config{Logger: logger, DefaultFeatureFlagsPollingInterval: 5 * time.Second})
	require.Equal(t, 5*time.Second, c.DefaultFeatureFlagsPollingInterval)
	require.Empty(t, logger.warnings())
}

func TestFeatureFlagsPollingIntervalNegativeIsRaisedWithWarning(t *testing.T) {
	for _, interval := range []time.Duration{-time.Nanosecond, -time.Hour} {
		logger := &recordingLogger{}
		c := makeConfig(Config{Logger: logger, DefaultFeatureFlagsPollingInterval: interval})
		require.Equal(t, 5*time.Second, c.DefaultFeatureFlagsPollingInterval)
		require.Equal(t, 5*time.Second, c.featureFlagsPollTick()())
		warnings := logger.warnings()
		require.Len(t, warnings, 1)
		require.Contains(t, warnings[0], "raised to 5s")
	}
}

func TestDisableFeatureFlagsPollingDisablesPolling(t *testing.T) {
	logger := &recordingLogger{}
	c := makeConfig(Config{
		Logger:                             logger,
		DisableFeatureFlagsPolling:         true,
		DefaultFeatureFlagsPollingInterval: time.Second,
		NextFeatureFlagsPollingTick:        func() time.Duration { return time.Minute },
	})
	require.Nil(t, c.featureFlagsPollTick(), "disabled polling overrides the interval and NextFeatureFlagsPollingTick")
	require.Empty(t, logger.warnings(), "no minimum warning when polling is disabled")
}

func TestNextFeatureFlagsPollingTickBelowMinimumIsRaisedWithOneWarning(t *testing.T) {
	logger := &recordingLogger{}
	c := makeConfig(Config{Logger: logger, NextFeatureFlagsPollingTick: func() time.Duration { return time.Millisecond }})
	tick := c.featureFlagsPollTick()
	require.Equal(t, 5*time.Second, tick())
	require.Equal(t, 5*time.Second, tick())
	warnings := logger.warnings()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "NextFeatureFlagsPollingTick")

	c = makeConfig(Config{Logger: logger, NextFeatureFlagsPollingTick: func() time.Duration { return time.Minute }})
	require.Equal(t, time.Minute, c.featureFlagsPollTick()())
	require.Len(t, logger.warnings(), 1)
}

func TestNextFeatureFlagsPollingTickSuppressesUnusedIntervalWarning(t *testing.T) {
	logger := &recordingLogger{}
	c := makeConfig(Config{
		Logger:                             logger,
		DefaultFeatureFlagsPollingInterval: time.Second,
		NextFeatureFlagsPollingTick:        func() time.Duration { return time.Minute },
	})
	require.Equal(t, time.Minute, c.featureFlagsPollTick()())
	require.Empty(t, logger.warnings(), "no minimum warning for an interval NextFeatureFlagsPollingTick overrides")
}

func TestFeatureFlagsPollingDisabledLoadsOnceAndReloadsManually(t *testing.T) {
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			polls.Add(1)
		}
		_, _ = w.Write([]byte(cachedFlagDefinitions))
	}))
	defer server.Close()

	var ticks atomic.Int64
	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                   server.URL,
		SecretKey:                  "phs_test",
		Logger:                     testLogger{},
		DisableFeatureFlagsPolling: true,
		NextFeatureFlagsPollingTick: func() time.Duration {
			ticks.Add(1)
			return time.Millisecond
		},
		minFeatureFlagsPollingInterval: time.Millisecond,
	})
	require.NoError(t, err)

	payload := FeatureFlagPayload{Key: "cached-flag", DistinctId: "user-1", OnlyEvaluateLocally: true, SendFeatureFlagEvents: Ptr(false)}
	value, err := client.GetFeatureFlag(payload)
	require.NoError(t, err)
	require.Equal(t, true, value, "the initial load enables local evaluation")
	require.Equal(t, int64(1), polls.Load())

	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(1), polls.Load(), "no recurring fetch when polling is disabled")

	require.NoError(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	require.Equal(t, int64(2), polls.Load(), "manual reload still fetches")
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(2), polls.Load(), "a manual reload does not start polling")

	client.(Disabler).Disable()
	client.(Disabler).Enable()
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, int64(2), polls.Load())

	require.NoError(t, client.Close())
	require.Zero(t, ticks.Load(), "no polling timer is scheduled")
}

func TestDisableFeatureFlagsPollingIgnoresAShortInterval(t *testing.T) {
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			polls.Add(1)
		}
		_, _ = w.Write([]byte(cachedFlagDefinitions))
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Logger:                             testLogger{},
		DisableFeatureFlagsPolling:         true,
		DefaultFeatureFlagsPollingInterval: time.Millisecond,
		minFeatureFlagsPollingInterval:     time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	_, err = client.GetFeatureFlag(FeatureFlagPayload{
		Key: "cached-flag", DistinctId: "user-1", OnlyEvaluateLocally: true, SendFeatureFlagEvents: Ptr(false),
	})
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(1), polls.Load(), "a short interval does not start polling while polling is disabled")
}

func TestFeatureFlagsPollingDisabledFailedLoadDoesNotStartPolling(t *testing.T) {
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			polls.Add(1)
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"type": "quota_limited"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                       server.URL,
		SecretKey:                      "phs_test",
		Logger:                         testLogger{},
		DisableFeatureFlagsPolling:     true,
		minFeatureFlagsPollingInterval: time.Millisecond,
	})
	require.NoError(t, err)
	require.Error(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(2), polls.Load(), "only the initial load and the manual reload fetch")
	require.NoError(t, client.Close())
}

func TestDisableFeatureFlagsPollingLogsOneWarning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(cachedFlagDefinitions))
	}))
	defer server.Close()

	for _, disabled := range []bool{true, false} {
		logger := &recordingLogger{}
		client, err := NewWithConfig("test-api-key", Config{
			Endpoint:                   server.URL,
			SecretKey:                  "phs_test",
			Logger:                     logger,
			DisableFeatureFlagsPolling: disabled,
		})
		require.NoError(t, err)
		require.NoError(t, client.Close())

		var polling []string
		for _, w := range logger.warnings() {
			if strings.Contains(w, "polling is disabled") {
				polling = append(polling, w)
			}
		}
		if !disabled {
			require.Empty(t, polling)
			continue
		}
		require.Len(t, polling, 1)
		require.Contains(t, polling[0], "ReloadFeatureFlags")
	}
}

func newPollingDisabledRetryClient(t *testing.T, clock *fakeClock, ok *atomic.Bool) (Client, *atomic.Int64) {
	t.Helper()
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			polls.Add(1)
			if !ok.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(cachedFlagDefinitions))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                   server.URL,
		SecretKey:                  "phs_test",
		Logger:                     testLogger{},
		DisableFeatureFlagsPolling: true,
		now:                        clock.now,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client, &polls
}

func readLocalFlag(client Client) (interface{}, error) {
	return client.GetFeatureFlag(FeatureFlagPayload{
		Key: "cached-flag", DistinctId: "user-1", OnlyEvaluateLocally: true, SendFeatureFlagEvents: Ptr(false),
	})
}

func requirePolls(t *testing.T, polls *atomic.Int64, want int64, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return polls.Load() == want }, time.Second, time.Millisecond, msg)
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, want, polls.Load(), msg)
}

func TestFeatureFlagsPollingDisabledRetriesFailedLoadOnReadWithBackoff(t *testing.T) {
	clock := newFakeClock()
	var ok atomic.Bool
	client, polls := newPollingDisabledRetryClient(t, clock, &ok)

	for i := 0; i < 20; i++ {
		_, err := readLocalFlag(client)
		require.Error(t, err, "a read during the backoff behaves as not loaded")
	}
	requirePolls(t, polls, 1, "reads within the first 5s do not retry")

	clock.advance(5 * time.Second)
	_, _ = readLocalFlag(client)
	requirePolls(t, polls, 2, "a read after 5s retries once")

	clock.advance(5 * time.Second)
	_, _ = readLocalFlag(client)
	requirePolls(t, polls, 2, "the backoff doubled to 10s")

	clock.advance(5 * time.Second)
	_, _ = readLocalFlag(client)
	requirePolls(t, polls, 3, "a read 10s after the second failure retries")

	// Backoff doubles to 20s, 40s, then stays at 60s.
	for _, wait := range []time.Duration{20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second} {
		clock.advance(wait - time.Second)
		_, _ = readLocalFlag(client)
		want := polls.Load()
		requirePolls(t, polls, want, "no retry before the backoff ends")
		clock.advance(time.Second)
		_, _ = readLocalFlag(client)
		requirePolls(t, polls, want+1, "a retry once the backoff ends")
	}
}

func TestFeatureFlagsPollingDisabledSuccessfulRetryStopsReadLoads(t *testing.T) {
	clock := newFakeClock()
	var ok atomic.Bool
	client, polls := newPollingDisabledRetryClient(t, clock, &ok)
	_, err := readLocalFlag(client)
	require.Error(t, err)
	requirePolls(t, polls, 1, "only the initial load")

	ok.Store(true)
	clock.advance(5 * time.Second)
	_, _ = readLocalFlag(client)
	requirePolls(t, polls, 2, "a read after 5s retries")
	value, err := readLocalFlag(client)
	require.NoError(t, err)
	require.Equal(t, true, value, "the retried definitions evaluate locally")

	ok.Store(false)
	clock.advance(30 * time.Minute)
	_, _ = readLocalFlag(client)
	requirePolls(t, polls, 2, "reads never load again after a success")
}

func TestFeatureFlagsPollingDisabledManualReloadIgnoresBackoffAndEndsRetries(t *testing.T) {
	clock := newFakeClock()
	var ok atomic.Bool
	client, polls := newPollingDisabledRetryClient(t, clock, &ok)
	_, _ = readLocalFlag(client)

	require.Error(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	require.Equal(t, int64(2), polls.Load(), "a manual reload is not limited by the backoff")

	ok.Store(true)
	require.NoError(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	ok.Store(false)
	clock.advance(time.Hour)
	value, err := readLocalFlag(client)
	require.NoError(t, err)
	require.Equal(t, true, value)
	requirePolls(t, polls, 3, "a successful manual reload ends read retries")
}

func TestFeatureFlagsPollingEnabledReadsDoNotRetryFailedLoad(t *testing.T) {
	clock := newFakeClock()
	var polls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			polls.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:  server.URL,
		SecretKey: "phs_test",
		Logger:    testLogger{},
		now:       clock.now,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	_, _ = readLocalFlag(client)
	clock.advance(time.Minute)
	_, _ = readLocalFlag(client)
	requirePolls(t, &polls, 1, "reads do not load while polling is enabled")
}

func TestFeatureFlagsPollingDisabledFailedManualReloadKeepsDefinitions(t *testing.T) {
	clock := newFakeClock()
	var ok atomic.Bool
	ok.Store(true)
	client, polls := newPollingDisabledRetryClient(t, clock, &ok)
	value, err := readLocalFlag(client)
	require.NoError(t, err)
	require.Equal(t, true, value)

	ok.Store(false)
	require.Error(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	require.Equal(t, int64(2), polls.Load())

	clock.advance(time.Hour)
	value, err = readLocalFlag(client)
	require.NoError(t, err)
	require.Equal(t, true, value, "a failed manual reload keeps the loaded definitions")
	requirePolls(t, polls, 2, "a failed manual reload starts no timer and no read retries")
}

func TestFeatureFlagsPollingDisabledReadsDuringInFlightRetryDoNotQueueAnother(t *testing.T) {
	clock := newFakeClock()
	var polls atomic.Int64
	retryStarted := make(chan struct{})
	releaseRetry := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			if polls.Add(1) == 2 {
				close(retryStarted)
				<-releaseRetry
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:                   server.URL,
		SecretKey:                  "phs_test",
		Logger:                     testLogger{},
		DisableFeatureFlagsPolling: true,
		now:                        clock.now,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	_, _ = readLocalFlag(client)
	clock.advance(5 * time.Second)
	_, _ = readLocalFlag(client)
	<-retryStarted

	for i := 0; i < 20; i++ {
		_, err := readLocalFlag(client)
		require.Error(t, err, "reads during the in-flight retry behave as not loaded")
	}
	close(releaseRetry)
	requirePolls(t, &polls, 2, "reads during an in-flight retry do not queue another one")
}

func TestFeatureFlagsPollingDisabledGetAllFlagsRetriesFailedLoad(t *testing.T) {
	clock := newFakeClock()
	var ok atomic.Bool
	client, polls := newPollingDisabledRetryClient(t, clock, &ok)
	payload := FeatureFlagPayloadNoKey{DistinctId: "user-1", OnlyEvaluateLocally: true}
	_, err := client.GetAllFlags(payload)
	require.Error(t, err)
	requirePolls(t, polls, 1, "only the initial load")

	ok.Store(true)
	clock.advance(5 * time.Second)
	_, _ = client.GetAllFlags(payload)
	requirePolls(t, polls, 2, "GetAllFlags after 5s retries")
	flags, err := client.GetAllFlags(payload)
	require.NoError(t, err)
	require.Equal(t, true, flags["cached-flag"])
}
