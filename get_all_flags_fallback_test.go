package posthog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func getAllFlagsFallbackServer(t *testing.T, definitions http.HandlerFunc, flags http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var flagsRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			definitions(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/flags") {
			flagsRequests.Add(1)
			flags(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server, &flagsRequests
}

func respondInternalServerError(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusInternalServerError)
}

func respondWith(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(body))
	}
}

func countQuotaLimitedWarnings(logger *captureLogger) int {
	count := 0
	for _, warning := range logger.snapshot() {
		if strings.Contains(warning, "PostHog feature flags quota limited") {
			count++
		}
	}
	return count
}

func TestGetAllFlagsFallsBackWhenInitialDefinitionsUnavailable(t *testing.T) {
	const remoteResponse = `{"flags": {"beta-ui": {"key": "beta-ui", "enabled": true}}}`

	for name, provider := range map[string]FlagDefinitionCacheProvider{
		"definitions request fails": nil,
		"cold cache provider":       &fakeFlagDefinitionCache{},
	} {
		t.Run(name, func(t *testing.T) {
			server, flagsRequests := getAllFlagsFallbackServer(t, respondInternalServerError, respondWith(remoteResponse))

			client, err := NewWithConfig("test-api-key", Config{
				SecretKey:                          "phs_secret",
				Endpoint:                           server.URL,
				DefaultFeatureFlagsPollingInterval: time.Hour,
				FlagDefinitionCacheProvider:        provider,
			})
			require.NoError(t, err)
			defer client.Close()

			flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123"})
			require.NoError(t, err)
			require.Equal(t, map[string]interface{}{"beta-ui": true}, flags)
			require.EqualValues(t, 1, flagsRequests.Load())
		})
	}
}

func TestGetAllFlagsOnlyEvaluateLocallyErrorsWhenInitialDefinitionsUnavailable(t *testing.T) {
	server, flagsRequests := getAllFlagsFallbackServer(t, respondInternalServerError, respondWith(`{"flags": {"beta-ui": {"key": "beta-ui", "enabled": true}}}`))

	client, err := NewWithConfig("test-api-key", Config{
		SecretKey:                          "phs_secret",
		Endpoint:                           server.URL,
		DefaultFeatureFlagsPollingInterval: time.Hour,
	})
	require.NoError(t, err)
	defer client.Close()

	flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123", OnlyEvaluateLocally: true})
	require.EqualError(t, err, "flags were not successfully fetched yet")
	require.Nil(t, flags)
	require.Zero(t, flagsRequests.Load())
}

func TestGetAllFlagsRemoteFallbackSkipsValuesWhenQuotaLimited(t *testing.T) {
	const definitions = `{"flags": [
		{"key": "local-flag", "active": true, "filters": {"groups": [{"properties": [], "rollout_percentage": 100}]}},
		{"key": "remote-flag", "active": true, "ensure_experience_continuity": true, "filters": {"groups": [{"properties": [], "rollout_percentage": 100}]}}
	]}`
	const quotaLimitedResponse = `{"featureFlags": {"local-flag": false, "remote-flag": true}, "quota_limited": ["feature_flags"]}`

	server, flagsRequests := getAllFlagsFallbackServer(t, respondWith(definitions), respondWith(quotaLimitedResponse))

	logger := &captureLogger{}
	client, err := NewWithConfig("test-api-key", Config{
		SecretKey:                          "phs_secret",
		Endpoint:                           server.URL,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		Logger:                             logger,
	})
	require.NoError(t, err)
	defer client.Close()

	flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123"})
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"local-flag": true}, flags)
	require.EqualValues(t, 1, flagsRequests.Load())
	require.Equal(t, 1, countQuotaLimitedWarnings(logger))
}

func TestGetAllFlagsColdStartFallbackReturnsNoValuesWhenQuotaLimited(t *testing.T) {
	server, flagsRequests := getAllFlagsFallbackServer(t, respondInternalServerError,
		respondWith(`{"featureFlags": {"beta-ui": true}, "quota_limited": ["feature_flags"]}`))

	logger := &captureLogger{}
	client, err := NewWithConfig("test-api-key", Config{
		SecretKey:                          "phs_secret",
		Endpoint:                           server.URL,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		Logger:                             logger,
	})
	require.NoError(t, err)
	defer client.Close()

	flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123"})
	require.NoError(t, err)
	require.Empty(t, flags)
	require.EqualValues(t, 1, flagsRequests.Load())
	require.Equal(t, 1, countQuotaLimitedWarnings(logger))
}

func TestGetAllFlagsColdStartFallbackReturnsRemoteError(t *testing.T) {
	server, flagsRequests := getAllFlagsFallbackServer(t, respondInternalServerError, respondInternalServerError)

	client, err := NewWithConfig("test-api-key", Config{
		SecretKey:                          "phs_secret",
		Endpoint:                           server.URL,
		DefaultFeatureFlagsPollingInterval: time.Hour,
	})
	require.NoError(t, err)
	defer client.Close()

	flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "flags were not successfully fetched yet")
	require.Empty(t, flags)
	require.Positive(t, flagsRequests.Load())
}
