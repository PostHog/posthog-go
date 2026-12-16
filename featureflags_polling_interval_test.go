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
