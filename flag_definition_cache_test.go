package posthog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const cachedFlagDefinitions = `{
	"flags": [
		{
			"key": "cached-flag",
			"active": true,
			"filters": {
				"groups": [{"properties": [], "rollout_percentage": 100}],
				"payloads": {"true": "{\"from\":\"cache\"}"}
			}
		},
		{
			"key": "cached-multivariate",
			"active": true,
			"filters": {
				"groups": [{"properties": [{"key": "id", "operator": "exact", "value": "1", "type": "cohort"}], "rollout_percentage": 100}],
				"multivariate": {"variants": [{"key": "control", "name": "Control", "rollout_percentage": 100}]}
			}
		}
	],
	"group_type_mapping": {"0": "company"},
	"cohorts": {
		"1": {
			"type": "OR",
			"values": [{"key": "plan", "operator": "exact", "value": ["enterprise"], "type": "person"}]
		}
	},
	"minimal_flag_called_events": true
}`

const malformedMultivariateDefinitions = `{"flags":[{
	"key": "malformed-multivariate",
	"active": true,
	"filters": {"multivariate": {"variants": [{"key": "control"}]}}
}]}`

type fakeFlagDefinitionCache struct {
	mu sync.Mutex

	shouldFetch    bool
	shouldFetchErr error
	cached         json.RawMessage
	getErr         error
	publishErr     error
	shutdownErr    error
	onShouldFetch  func(ctx context.Context)
	onShutdown     func(ctx context.Context) error

	shouldFetchCalls int
	getCalls         int
	published        []json.RawMessage
	shutdownCalls    int
}

func (c *fakeFlagDefinitionCache) ShouldFetchFlagDefinitions(ctx context.Context) (bool, error) {
	c.mu.Lock()
	c.shouldFetchCalls++
	onShouldFetch := c.onShouldFetch
	shouldFetch, err := c.shouldFetch, c.shouldFetchErr
	c.mu.Unlock()

	if onShouldFetch != nil {
		onShouldFetch(ctx)
	}
	return shouldFetch, err
}

func (c *fakeFlagDefinitionCache) GetFlagDefinitions(context.Context) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	return c.cached, c.getErr
}

func (c *fakeFlagDefinitionCache) OnFlagDefinitionsReceived(_ context.Context, data json.RawMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.published = append(c.published, data)
	return c.publishErr
}

func (c *fakeFlagDefinitionCache) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	c.shutdownCalls++
	onShutdown := c.onShutdown
	err := c.shutdownErr
	c.mu.Unlock()

	if onShutdown != nil {
		return onShutdown(ctx)
	}
	return err
}

func (c *fakeFlagDefinitionCache) calls() (shouldFetch, get, shutdown int, published []json.RawMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shouldFetchCalls, c.getCalls, c.shutdownCalls, append([]json.RawMessage(nil), c.published...)
}

func definitionsServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, func() int) {
	t.Helper()

	var mu sync.Mutex
	requests := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		requests++
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(server.Close)

	return server, func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
}

func serveDefinitions(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"etag-1"`)
		_, _ = w.Write([]byte(body))
	}
}

// newCachingTestPoller builds a poller wired to a cache provider without starting the
// polling goroutine.
func newCachingTestPoller(t *testing.T, serverURL string, provider FlagDefinitionCacheProvider) *FeatureFlagsPoller {
	t.Helper()

	poller := newTestPoller(t, serverURL)
	poller.cacheProvider = provider

	poller.firstFeatureFlagRequestFinished = make(chan bool)
	close(poller.firstFeatureFlagRequestFinished)

	poller.shutdownDone = make(chan bool)
	close(poller.shutdownDone)

	return poller
}

// newRunningCachingPoller starts a real polling goroutine so that shutdown tests
// exercise the hand-off between shutdownPoller and run.
func newRunningCachingPoller(t *testing.T, serverURL string, provider FlagDefinitionCacheProvider) *FeatureFlagsPoller {
	t.Helper()

	poller, err := newFeatureFlagsPoller(
		"test-api-key",
		"test-personal-key",
		newDefaultLogger(false),
		serverURL,
		http.Client{},
		func() time.Duration { return time.Hour },
		10*time.Second,
		nil,
		false,
		provider,
	)
	require.NoError(t, err)
	return poller
}

func TestFlagDefinitionCacheLeaderFetchesAndPublishes(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests(), "the elected instance fetches from the API")

	shouldFetchCalls, getCalls, _, published := provider.calls()
	require.Equal(t, 1, shouldFetchCalls)
	require.Zero(t, getCalls, "the fetching instance has no reason to read the cache")
	require.Len(t, published, 1, "fetched definitions are published for the other instances")

	require.Equal(t, cachedFlagDefinitions, string(published[0]))

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
	require.Equal(t, `"etag-1"`, state.flagsEtag)
}

func TestFlagDefinitionCacheFollowerReadsCacheInsteadOfAPI(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, cached: json.RawMessage(cachedFlagDefinitions)}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Zero(t, requests(), "a follower must not call the API")

	shouldFetchCalls, getCalls, _, published := provider.calls()
	require.Equal(t, 1, shouldFetchCalls)
	require.Equal(t, 1, getCalls)
	require.Empty(t, published, "a follower must not publish definitions it did not fetch")

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
	require.Equal(t, map[string]string{"0": "company"}, state.groups)
	require.True(t, state.minimalFlagCalledEvents, "the gate travels with the cached definitions")
	require.Empty(t, state.flagsEtag, "cached definitions must not inherit an ETag")

	require.Contains(t, state.flagsByKey, "cached-flag")
	require.Equal(t, `{"from":"cache"}`, state.flagsByKey["cached-flag"].Filters.DecodedPayloads["true"])
	require.Len(t, state.flagsByKey["cached-multivariate"].Filters.VariantLookupTable, 1)
	require.Len(t, state.cohorts["1"].ParsedValues, 1)
}

func TestFlagDefinitionCacheEvaluatesFlagsLoadedFromCache(t *testing.T) {
	leader := &fakeFlagDefinitionCache{shouldFetch: true}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	leaderPoller := newCachingTestPoller(t, server.URL, leader)
	leaderPoller.fetchNewFeatureFlags()

	_, _, _, published := leader.calls()
	require.Len(t, published, 1)

	follower := &fakeFlagDefinitionCache{shouldFetch: false, cached: published[0]}
	followerPoller := newCachingTestPoller(t, server.URL, follower)
	followerPoller.fetchNewFeatureFlags()

	for name, poller := range map[string]*FeatureFlagsPoller{"leader": leaderPoller, "follower": followerPoller} {
		value, isLocal, err := poller.GetFeatureFlag(FeatureFlagPayload{
			Key:                 "cached-flag",
			DistinctId:          "user-1",
			OnlyEvaluateLocally: true,
		})
		require.NoError(t, err, name)
		require.True(t, isLocal, name)
		require.Equal(t, true, value, name)

		payload, err := poller.GetFeatureFlagPayload(FeatureFlagPayload{
			Key:                 "cached-flag",
			DistinctId:          "user-1",
			OnlyEvaluateLocally: true,
		})
		require.NoError(t, err, name)
		require.Equal(t, `{"from":"cache"}`, payload, name)

		variant, isLocal, err := poller.GetFeatureFlag(FeatureFlagPayload{
			Key:                 "cached-multivariate",
			DistinctId:          "user-1",
			PersonProperties:    Properties{"plan": "enterprise"},
			OnlyEvaluateLocally: true,
		})
		require.NoError(t, err, name)
		require.True(t, isLocal, name)
		require.Equal(t, "control", variant, name)
	}
}

func TestFlagDefinitionCacheEmptyFlagsIsAHit(t *testing.T) {
	provider := &fakeFlagDefinitionCache{
		shouldFetch: false,
		cached:      json.RawMessage(`{"flags":[]}`),
	}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Zero(t, requests(), "empty definitions from the cache are a hit, not a miss")

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Empty(t, state.featureFlags)
}

func TestFlagDefinitionCacheMissingFlagsIsAMiss(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, cached: json.RawMessage(`{}`)}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests(), "definitions without a flags key are unusable, so fetch instead")

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheUnusableDefinitionsKeepTheLoadedOnes(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()
	require.Equal(t, 1, requests())

	provider.mu.Lock()
	provider.shouldFetch = false
	provider.cached = json.RawMessage(malformedMultivariateDefinitions)
	provider.mu.Unlock()

	require.NotPanics(t, func() { _ = poller.fetchNewFeatureFlags() })

	require.Equal(t, 1, requests(), "warm definitions are kept, so there is nothing to recover")
	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
	require.Contains(t, state.flagsByKey, "cached-flag")
}

func TestFlagDefinitionCacheUnusableDefinitionsFetchWithoutWarmState(t *testing.T) {
	provider := &fakeFlagDefinitionCache{
		shouldFetch: false,
		cached:      json.RawMessage(malformedMultivariateDefinitions),
	}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	require.NotPanics(t, func() { _ = poller.fetchNewFeatureFlags() })

	require.Equal(t, 1, requests())
	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheMissWithoutDefinitionsFetchesAnyway(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, cached: nil}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests())

	_, getCalls, _, published := provider.calls()
	require.Equal(t, 1, getCalls)
	require.Empty(t, published, "an instance that was told not to fetch must not publish")

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheMissKeepsDefinitionsAlreadyLoaded(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()
	require.Equal(t, 1, requests())

	provider.mu.Lock()
	provider.shouldFetch = false
	provider.cached = nil
	provider.mu.Unlock()

	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests(), "stale definitions are preferred over ignoring the cache provider")
	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheShouldFetchErrorFallsBackToAPI(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, shouldFetchErr: errors.New("redis down")}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests())

	_, getCalls, _, published := provider.calls()
	require.Zero(t, getCalls)
	require.Len(t, published, 1, "the fallback fetch is treated as a normal fetch")

	state := poller.state.Load()
	require.NotNil(t, state)
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheGetErrorIsTreatedAsAMiss(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, getErr: errors.New("redis down")}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)

	poller.fetchNewFeatureFlags()
	require.Equal(t, 1, requests())
	require.NotNil(t, poller.state.Load())

	poller.fetchNewFeatureFlags()
	require.Equal(t, 1, requests())
	require.Len(t, poller.state.Load().featureFlags, 2)
}

func TestFlagDefinitionCachePublishErrorKeepsDefinitionsInMemory(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true, publishErr: errors.New("redis down")}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests())
	state := poller.state.Load()
	require.NotNil(t, state, "a cache that cannot store definitions does not stop this instance")
	require.Len(t, state.featureFlags, 2)
}

func TestFlagDefinitionCacheNotModifiedRepublishesDefinitions(t *testing.T) {
	var requestCount int
	server, requests := definitionsServer(t, func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Header().Set("ETag", `"etag-1"`)
		if requestCount == 1 {
			_, _ = w.Write([]byte(cachedFlagDefinitions))
			return
		}
		require.Equal(t, `"etag-1"`, r.Header.Get("If-None-Match"))
		w.WriteHeader(http.StatusNotModified)
	})

	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	poller := newCachingTestPoller(t, server.URL, provider)

	poller.fetchNewFeatureFlags()
	poller.fetchNewFeatureFlags()

	require.Equal(t, 2, requests())

	_, _, _, published := provider.calls()
	require.Len(t, published, 2)
	require.Equal(t, cachedFlagDefinitions, string(published[1]), "the 304 republishes the complete snapshot")
}

func TestFlagDefinitionCacheNotModifiedDoesNotPublishForFollowers(t *testing.T) {
	var notModified atomic.Int32
	server, requests := definitionsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"etag-1"`)
		if r.Header.Get("If-None-Match") == `"etag-1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(cachedFlagDefinitions))
	})

	provider := &fakeFlagDefinitionCache{shouldFetch: false}
	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()
	poller.fetchFlagDefinitions(false)

	require.Equal(t, 2, requests())
	require.Equal(t, int32(1), notModified.Load())
	require.Contains(t, poller.state.Load().flagsByKey, "cached-flag")
	_, _, _, published := provider.calls()
	require.Empty(t, published)
}

func TestFlagDefinitionCacheQuotaLimitedDoesNotPublish(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, requests := definitionsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
	})

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests())
	_, _, _, published := provider.calls()
	require.Empty(t, published)
}

func TestFlagDefinitionCacheProviderNotCalledWithoutConfiguration(t *testing.T) {
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newTestPoller(t, server.URL)
	poller.fetchNewFeatureFlags()

	require.Equal(t, 1, requests())
	require.NotNil(t, poller.state.Load())
}

func TestFlagDefinitionCachePublishesTheEndpointPayloadVerbatim(t *testing.T) {
	const served = `{
		"flags": [{
			"id": 42,
			"version": 7,
			"key": "rich-flag",
			"active": true,
			"filters": {
				"groups": [{"properties": [], "rollout_percentage": 100}],
				"future_filter": {"nested": [1, {"deep": true}]}
			},
			"metadata": {"owner": "growth"}
		}],
		"group_type_mapping": {"0": "company"},
		"cohorts": {"1": {"type": "OR", "values": [], "future_field": "kept"}},
		"minimal_flag_called_events": true
	}`

	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, _ := definitionsServer(t, serveDefinitions(served))

	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	_, _, _, published := provider.calls()
	require.Len(t, published, 1)

	require.Equal(t, served, string(published[0]), "fields this SDK does not model must survive a JSON cache")

	follower := &fakeFlagDefinitionCache{shouldFetch: false, cached: published[0]}
	followerPoller := newCachingTestPoller(t, server.URL, follower)
	followerPoller.fetchNewFeatureFlags()
	require.Contains(t, followerPoller.state.Load().flagsByKey, "rich-flag")
}

func TestFlagDefinitionCacheShutdownReleasesProvider(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newRunningCachingPoller(t, server.URL, provider)

	<-poller.firstFeatureFlagRequestFinished
	poller.shutdownPoller(context.Background())

	_, _, shutdownCalls, _ := provider.calls()
	require.Equal(t, 1, shutdownCalls, "shutdownPoller waits for the provider to be released")

	select {
	case <-poller.shutdownDone:
	default:
		t.Fatal("Shutdown ran while the polling loop was still running")
	}
}

func TestFlagDefinitionCacheShutdownErrorDoesNotBlockShutdown(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: true, shutdownErr: errors.New("redis down")}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newRunningCachingPoller(t, server.URL, provider)
	<-poller.firstFeatureFlagRequestFinished

	done := make(chan struct{})
	go func() {
		poller.shutdownPoller(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownPoller did not return after a failing provider shutdown")
	}

	_, _, shutdownCalls, _ := provider.calls()
	require.Equal(t, 1, shutdownCalls)
}

func TestFlagDefinitionCacheShutdownUsesTheCallerDeadline(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool

	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShutdown: func(ctx context.Context) error {
			deadline, hasDeadline = ctx.Deadline()
			return nil
		},
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newRunningCachingPoller(t, server.URL, provider)
	<-poller.firstFeatureFlagRequestFinished

	callerDeadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), callerDeadline)
	defer cancel()
	poller.shutdownPoller(ctx)

	require.True(t, hasDeadline, "Shutdown was handed a context with no deadline")
	require.Equal(t, callerDeadline, deadline, "the provider must not get its own, longer deadline")
}

func TestFlagDefinitionCacheShutdownWaitsForAnInFlightProviderCall(t *testing.T) {
	fetching := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	shutdownStarted := make(chan struct{})

	var inFlight atomic.Int32
	var inFlightAtShutdown int32

	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShouldFetch: func(context.Context) {
			inFlight.Add(1)
			defer inFlight.Add(-1)
			close(fetching)
			<-release
		},
		onShutdown: func(context.Context) error {
			inFlightAtShutdown = inFlight.Load()
			close(shutdownStarted)
			return nil
		},
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newRunningCachingPoller(t, server.URL, provider)

	awaitTestValue(t, fetching)

	done := make(chan struct{})
	go func() {
		poller.shutdownPoller(context.Background())
		close(done)
	}()

	select {
	case <-shutdownStarted:
		t.Fatal("Shutdown ran while a provider call was still in flight")
	case <-time.After(100 * time.Millisecond):
	}

	unblock()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownPoller never returned")
	}

	require.Zero(t, inFlightAtShutdown, "Shutdown must not overlap another provider call")
}

func TestFlagDefinitionCacheCloseDeadlineReachesTheProvider(t *testing.T) {
	entered := make(chan struct{})
	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShutdown: func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	client, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Millisecond,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		ShutdownTimeout:                    20 * time.Millisecond,
		FlagDefinitionCacheProvider:        provider,
	})
	require.NoError(t, err)

	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()

	select {
	case err := <-closed:
		require.ErrorContains(t, err, "shutdown timeout")
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung on a provider that waits for its context")
	}

	select {
	case <-entered:
	default:
		t.Fatal("the provider was never asked to shut down")
	}
}

// providerTimeline records provider calls in order across goroutines.
type providerTimeline struct {
	mu     sync.Mutex
	events []string
}

func (tl *providerTimeline) record(event string) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.events = append(tl.events, event)
}

func (tl *providerTimeline) snapshot() []string {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return append([]string(nil), tl.events...)
}

// blockingContextAwareProvider is stuck in ShouldFetchFlagDefinitions until its
// context is cancelled, the shape of a Redis client honouring ctx on a slow lock.
func blockingContextAwareProvider(timeline *providerTimeline, fetching chan<- struct{}) *fakeFlagDefinitionCache {
	return &fakeFlagDefinitionCache{
		shouldFetch: false,
		onShouldFetch: func(ctx context.Context) {
			fetching <- struct{}{}
			<-ctx.Done()
			timeline.record("should-fetch returned")
		},
		onShutdown: func(context.Context) error {
			timeline.record("shutdown")
			return nil
		},
	}
}

func TestFlagDefinitionCacheExpiredDeadlineCancelsPollingBeforeShutdown(t *testing.T) {
	timeline := &providerTimeline{}
	fetching := make(chan struct{}, 1)
	provider := blockingContextAwareProvider(timeline, fetching)
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	poller := newRunningCachingPoller(t, server.URL, provider)
	awaitTestValue(t, fetching)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	go func() {
		poller.shutdownPoller(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownPoller did not return after cancelling the in-flight provider call")
	}

	require.Eventually(t, func() bool { return len(timeline.snapshot()) == 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{"should-fetch returned", "shutdown"}, timeline.snapshot())

	_, getCalls, shutdownCalls, published := provider.calls()
	require.Zero(t, getCalls, "a cancelled poll must not go on to read the cache")
	require.Empty(t, published)
	require.Equal(t, 1, shutdownCalls)
}

func TestFlagDefinitionCacheCloseDeadlineWithActiveProviderCallStaysOrdered(t *testing.T) {
	timeline := &providerTimeline{}
	fetching := make(chan struct{}, 1)
	provider := blockingContextAwareProvider(timeline, fetching)
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	client, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Millisecond,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
	})
	require.NoError(t, err)
	defer client.Close()
	awaitTestValue(t, fetching)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	closed := make(chan error, 1)
	go func() { closed <- client.CloseWithContext(ctx) }()

	select {
	case err := <-closed:
		require.ErrorContains(t, err, "shutdown timeout")
	case <-time.After(5 * time.Second):
		t.Fatal("CloseWithContext hung behind an in-flight provider call")
	}

	require.Eventually(t, func() bool { return len(timeline.snapshot()) == 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{"should-fetch returned", "shutdown"}, timeline.snapshot())

	_, getCalls, shutdownCalls, _ := provider.calls()
	require.Zero(t, getCalls, "no provider call may follow cleanup")
	require.Equal(t, 1, shutdownCalls)
}

func TestFlagDefinitionCachePostTimeoutShutdownDoesNotLogFalseError(t *testing.T) {
	timeline := &providerTimeline{}
	fetching := make(chan struct{}, 1)
	provider := blockingContextAwareProvider(timeline, fetching)
	logger := &cacheProviderErrorLogger{}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	cli, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Millisecond,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
		Logger:                             logger,
	})
	require.NoError(t, err)
	defer cli.Close()
	awaitTestValue(t, fetching)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	require.ErrorContains(t, cli.CloseWithContext(ctx), "shutdown timeout")
	require.Eventually(t, func() bool { return len(timeline.snapshot()) == 2 }, 5*time.Second, time.Millisecond)
	select {
	case <-cli.(*client).featureFlagsPoller.shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not finish shutting down")
	}
	require.False(t, logger.contains("Cache provider Shutdown failed"))
}

func TestFlagDefinitionCachePostTimeoutShutdownDoneWaitsForShutdown(t *testing.T) {
	timeline := &providerTimeline{}
	fetching := make(chan struct{}, 1)
	provider := blockingContextAwareProvider(timeline, fetching)
	shutdownCtxErr := make(chan error, 1)
	provider.onShutdown = func(ctx context.Context) error {
		shutdownCtxErr <- ctx.Err()
		time.Sleep(100 * time.Millisecond)
		timeline.record("shutdown finished")
		return nil
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	cli, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Millisecond,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
	})
	require.NoError(t, err)
	defer cli.Close()
	awaitTestValue(t, fetching)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	require.ErrorContains(t, cli.CloseWithContext(ctx), "shutdown timeout")
	require.NoError(t, awaitTestValue(t, shutdownCtxErr), "cleanup after the caller's deadline gets a live context")
	select {
	case <-cli.(*client).featureFlagsPoller.shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not finish shutting down")
	}
	require.Equal(t, []string{"should-fetch returned", "shutdown finished"}, timeline.snapshot(),
		"poller.shutdownDone closed before provider.Shutdown finished")
}

func TestFlagDefinitionCacheExpiredCloseOfAnUnstartedPollerReturnsImmediately(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	shutdownCtxErr := make(chan error, 1)
	provider := &fakeFlagDefinitionCache{
		onShutdown: func(ctx context.Context) error {
			shutdownCtxErr <- ctx.Err()
			<-release
			return nil
		},
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	cli, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
		Disabled:                           true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	closed := make(chan error, 1)
	go func() { closed <- cli.CloseWithContext(ctx) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("CloseWithContext with an expired context waited for the provider's Shutdown")
	}
	require.NoError(t, awaitTestValue(t, shutdownCtxErr), "cleanup after the caller's deadline gets a live context")
}

func TestFlagDefinitionCacheProviderThroughClient(t *testing.T) {
	provider := &fakeFlagDefinitionCache{shouldFetch: false, cached: json.RawMessage(cachedFlagDefinitions)}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))

	client, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Millisecond,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
	})
	require.NoError(t, err)

	value, err := client.GetFeatureFlag(FeatureFlagPayload{
		Key:                 "cached-flag",
		DistinctId:          "user-1",
		OnlyEvaluateLocally: true,
	})
	require.NoError(t, err)
	require.Equal(t, true, value)
	require.Zero(t, requests(), "definitions came from the cache, not the API")

	require.NoError(t, client.Close())

	_, getCalls, shutdownCalls, _ := provider.calls()
	require.GreaterOrEqual(t, getCalls, 1)
	require.Equal(t, 1, shutdownCalls, "closing the client releases the provider")
}
