package posthog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stuckFlagDefinitionCache ignores its context: every enabled method blocks until
// release is closed.
type stuckFlagDefinitionCache struct {
	fakeFlagDefinitionCache
	release     chan struct{}
	stuckFetch  bool
	stuckGet    bool
	stuckStore  bool
	stuckClose  bool
	releaseOnce sync.Once
}

func newStuckFlagDefinitionCache(t *testing.T) *stuckFlagDefinitionCache {
	c := &stuckFlagDefinitionCache{release: make(chan struct{})}
	t.Cleanup(c.unblock)
	return c
}

func (c *stuckFlagDefinitionCache) unblock() { c.releaseOnce.Do(func() { close(c.release) }) }

func (c *stuckFlagDefinitionCache) ShouldFetchFlagDefinitions(ctx context.Context) (bool, error) {
	if c.stuckFetch {
		<-c.release
	}
	return c.fakeFlagDefinitionCache.ShouldFetchFlagDefinitions(ctx)
}

func (c *stuckFlagDefinitionCache) GetFlagDefinitions(ctx context.Context) (json.RawMessage, error) {
	if c.stuckGet {
		<-c.release
	}
	return c.fakeFlagDefinitionCache.GetFlagDefinitions(ctx)
}

func (c *stuckFlagDefinitionCache) OnFlagDefinitionsReceived(ctx context.Context, data json.RawMessage) error {
	if c.stuckStore {
		<-c.release
	}
	return c.fakeFlagDefinitionCache.OnFlagDefinitionsReceived(ctx, data)
}

func (c *stuckFlagDefinitionCache) Shutdown(ctx context.Context) error {
	if c.stuckClose {
		<-c.release
	}
	return c.fakeFlagDefinitionCache.Shutdown(ctx)
}

// panickingFlagDefinitionCache panics in every enabled method.
type panickingFlagDefinitionCache struct {
	fakeFlagDefinitionCache
	panicFetch bool
	panicGet   bool
	panicStore bool
	panicClose bool
}

func (c *panickingFlagDefinitionCache) ShouldFetchFlagDefinitions(ctx context.Context) (bool, error) {
	if c.panicFetch {
		panic("should fetch boom")
	}
	return c.fakeFlagDefinitionCache.ShouldFetchFlagDefinitions(ctx)
}

func (c *panickingFlagDefinitionCache) GetFlagDefinitions(ctx context.Context) (json.RawMessage, error) {
	if c.panicGet {
		panic("get boom")
	}
	return c.fakeFlagDefinitionCache.GetFlagDefinitions(ctx)
}

func (c *panickingFlagDefinitionCache) OnFlagDefinitionsReceived(ctx context.Context, data json.RawMessage) error {
	if c.panicStore {
		panic("store boom")
	}
	return c.fakeFlagDefinitionCache.OnFlagDefinitionsReceived(ctx, data)
}

func (c *panickingFlagDefinitionCache) Shutdown(ctx context.Context) error {
	if c.panicClose {
		panic("shutdown boom")
	}
	return c.fakeFlagDefinitionCache.Shutdown(ctx)
}

type cacheProviderErrorLogger struct {
	mu     sync.Mutex
	errors []string
}

func (l *cacheProviderErrorLogger) Debugf(string, ...interface{}) {}
func (l *cacheProviderErrorLogger) Logf(string, ...interface{})   {}
func (l *cacheProviderErrorLogger) Warnf(string, ...interface{})  {}
func (l *cacheProviderErrorLogger) Errorf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprintf(format, args...))
}

func (l *cacheProviderErrorLogger) contains(substrings ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, message := range l.errors {
		matched := true
		for _, s := range substrings {
			if !strings.Contains(message, s) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

const testCacheProviderTimeout = 50 * time.Millisecond

func newTimedCachingTestPoller(t *testing.T, serverURL string, provider FlagDefinitionCacheProvider) (*FeatureFlagsPoller, *cacheProviderErrorLogger) {
	t.Helper()
	poller := newCachingTestPoller(t, serverURL, provider)
	poller.cacheProviderTimeout = testCacheProviderTimeout
	logger := &cacheProviderErrorLogger{}
	poller.Logger = logger
	return poller, logger
}

func fetchWithin(t *testing.T, poller *FeatureFlagsPoller) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = poller.fetchNewFeatureFlags()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh is stuck behind a provider that ignores its context")
	}
}

func TestFlagDefinitionCacheShouldFetchTimeoutFallsBackToAPI(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

	fetchWithin(t, poller)

	require.Equal(t, 1, requests())
	require.Len(t, poller.state.Load().featureFlags, 2)
	require.True(t, logger.contains("ShouldFetchFlagDefinitions", "deadline exceeded"))
}

func TestFlagDefinitionCacheShouldFetchGetsADeadline(t *testing.T) {
	var hasDeadline bool
	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShouldFetch: func(ctx context.Context) {
			_, hasDeadline = ctx.Deadline()
		},
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller := newCachingTestPoller(t, server.URL, provider)

	fetchWithin(t, poller)

	require.True(t, hasDeadline)
}

func TestCacheProviderCallsAcquireRespectsAnExpiredDeadline(t *testing.T) {
	var calls cacheProviderCalls
	require.False(t, calls.acquire(time.Now().Add(-time.Millisecond)),
		"an idle provider is not claimed once the deadline has passed")
	require.True(t, calls.acquire(time.Time{}))
	calls.release()
}

func TestFlagDefinitionCacheResultAfterDeadlineIsIgnored(t *testing.T) {
	poller := &FeatureFlagsPoller{cacheProviderTimeout: time.Millisecond}

	// Which select branch wins is random, so repeat to cover the result arriving
	// just as the deadline passes.
	for i := 0; i < 200; i++ {
		fetch, err := callCacheProvider(poller, context.Background(), time.Time{}, func(ctx context.Context) (bool, error) {
			// Finish just after the deadline, before the waiting select notices it.
			deadline, _ := ctx.Deadline()
			for time.Now().Before(deadline) {
			}
			return false, nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded, "attempt %d", i)
		require.False(t, fetch)
		poller.cacheProviderCalls.waitIdle()
	}
}

func TestFlagDefinitionCacheGetTimeoutKeepsLoadedDefinitions(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.shouldFetch = true
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, logger := newTimedCachingTestPoller(t, server.URL, provider)
	fetchWithin(t, poller)
	require.Equal(t, 1, requests())

	provider.mu.Lock()
	provider.shouldFetch = false
	provider.mu.Unlock()
	provider.stuckGet = true

	fetchWithin(t, poller)

	require.Equal(t, 1, requests())
	require.Len(t, poller.state.Load().featureFlags, 2)
	require.True(t, logger.contains("GetFlagDefinitions", "deadline exceeded"))
}

func TestFlagDefinitionCacheStoreTimeoutKeepsFetchedDefinitions(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.shouldFetch = true
	provider.stuckStore = true
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

	fetchWithin(t, poller)

	require.Len(t, poller.state.Load().featureFlags, 2)
	require.True(t, logger.contains("OnFlagDefinitionsReceived", "deadline exceeded"))
}

func TestFlagDefinitionCacheAbandonedCallBlocksOverlappingCalls(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	provider.shouldFetch = true
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

	fetchWithin(t, poller)
	fetchWithin(t, poller)

	shouldFetchCalls, _, _, published := provider.calls()
	require.Zero(t, shouldFetchCalls, "the stuck call has not returned yet")
	require.Empty(t, published, "no call may overlap the stuck one")
	require.Equal(t, 2, requests())
	require.True(t, logger.contains("ShouldFetchFlagDefinitions", "earlier call"))

	provider.unblock()
	poller.cacheProviderCalls.waitIdle()

	fetchWithin(t, poller)
	_, _, _, published = provider.calls()
	require.Len(t, published, 1, "calls resume once the stuck call returns")
}

func TestFlagDefinitionCacheFirstLoadIsNotBlockedByAStuckProvider(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, err := newStoppedFeatureFlagsPoller("test-api-key", "test-personal-key", newDefaultLogger(false),
		server.URL, http.Client{}, func() time.Duration { return time.Hour }, 10*time.Second, nil, false, provider)
	require.NoError(t, err)
	poller.cacheProviderTimeout = testCacheProviderTimeout
	poller.start()
	t.Cleanup(func() {
		provider.unblock()
		poller.shutdownPoller(context.Background())
	})

	select {
	case <-poller.firstFeatureFlagRequestFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("local evaluation is blocked behind a provider that ignores its context")
	}
	require.Equal(t, 1, requests())
	require.NotNil(t, poller.state.Load())
}

func TestFlagDefinitionCacheShutdownIsBoundedWithoutACallerDeadline(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.shouldFetch = true
	provider.stuckClose = true
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, err := newStoppedFeatureFlagsPoller("test-api-key", "test-personal-key", newDefaultLogger(false),
		server.URL, http.Client{}, func() time.Duration { return time.Hour }, 10*time.Second, nil, false, provider)
	require.NoError(t, err)
	poller.cacheProviderTimeout = testCacheProviderTimeout
	logger := &cacheProviderErrorLogger{}
	poller.Logger = logger
	poller.start()
	<-poller.firstFeatureFlagRequestFinished

	done := make(chan struct{})
	go func() {
		poller.shutdownPoller(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownPoller hung on a provider Shutdown that ignores its context")
	}
	require.True(t, logger.contains("Shutdown", "deadline exceeded"))
}

func TestFlagDefinitionCacheShutdownDeferredWhileAnAbandonedCallRuns(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, logger := newTimedCachingTestPoller(t, server.URL, provider)
	fetchWithin(t, poller)

	done := make(chan struct{})
	go func() {
		poller.shutdownCacheProvider(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited forever for an abandoned provider call")
	}

	_, _, shutdownCalls, _ := provider.calls()
	require.Zero(t, shutdownCalls, "Shutdown must not overlap another provider call")
	require.True(t, logger.contains("Shutdown", "earlier call"))

	// Once the stuck call returns, the provider still gets its cleanup, exactly once.
	provider.unblock()
	require.Eventually(t, func() bool {
		_, _, shutdownCalls, _ := provider.calls()
		return shutdownCalls == 1
	}, 5*time.Second, time.Millisecond, "Shutdown runs once the stuck call returns")
	time.Sleep(50 * time.Millisecond)
	_, _, shutdownCalls, _ = provider.calls()
	require.Equal(t, 1, shutdownCalls)

	// No provider call starts after Shutdown, and Shutdown never runs twice.
	fetchCalls, getCalls, _, _ := provider.calls()
	fetchWithin(t, poller)
	poller.shutdownCacheProvider(context.Background())
	afterFetch, afterGet, afterShutdown, _ := provider.calls()
	require.Equal(t, fetchCalls, afterFetch)
	require.Equal(t, getCalls, afterGet)
	require.Equal(t, 1, afterShutdown)
}

func TestFlagDefinitionCacheCloseWithoutTimeoutSkipsTheFetchAfterAStuckShouldFetch(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShouldFetch: func(context.Context) {
			entered <- struct{}{}
			<-release
		},
	}
	server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, err := newStoppedFeatureFlagsPoller("test-api-key", "test-personal-key", newDefaultLogger(false),
		server.URL, http.Client{}, func() time.Duration { return time.Hour }, 10*time.Second, nil, false, provider)
	require.NoError(t, err)
	poller.cacheProviderTimeout = 200 * time.Millisecond
	poller.start()
	awaitTestValue(t, entered)

	done := make(chan struct{})
	started := time.Now()
	go func() {
		poller.shutdownPoller(context.Background())
		close(done)
	}()
	awaitTestValue(t, poller.shutdown)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdownPoller hung behind a stuck ShouldFetchFlagDefinitions")
	}
	require.Less(t, time.Since(started), 350*time.Millisecond,
		"Close waited longer than one cacheProviderTimeout for the stuck call")
	require.Zero(t, requests(), "no flag definitions fetch after Close")
}

func TestFlagDefinitionCacheClientCloseWithoutTimeoutIsBounded(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.shouldFetch = false
	provider.cached = json.RawMessage(cachedFlagDefinitions)
	provider.stuckClose = true
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	cli, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
		Disabled:                           true,
	})
	require.NoError(t, err)
	cli.(*client).featureFlagsPoller.cacheProviderTimeout = testCacheProviderTimeout

	closed := make(chan error, 1)
	go func() { closed <- cli.Close() }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close with no ShutdownTimeout hung on a provider Shutdown")
	}
}

func TestFlagDefinitionCacheProviderPanicsAreRecovered(t *testing.T) {
	t.Run("ShouldFetchFlagDefinitions falls back to the API", func(t *testing.T) {
		provider := &panickingFlagDefinitionCache{panicFetch: true}
		server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
		poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

		fetchWithin(t, poller)

		require.Equal(t, 1, requests())
		require.Len(t, poller.state.Load().featureFlags, 2)
		require.True(t, logger.contains("ShouldFetchFlagDefinitions", "panic (string)"))
		require.False(t, logger.contains("should fetch boom"), "the panic value can hold secrets, so only its type is logged")
	})

	t.Run("GetFlagDefinitions is a miss that keeps loaded definitions", func(t *testing.T) {
		provider := &panickingFlagDefinitionCache{}
		provider.shouldFetch = true
		server, requests := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
		poller, logger := newTimedCachingTestPoller(t, server.URL, provider)
		fetchWithin(t, poller)

		provider.mu.Lock()
		provider.shouldFetch = false
		provider.mu.Unlock()
		provider.panicGet = true
		fetchWithin(t, poller)

		require.Equal(t, 1, requests())
		require.Len(t, poller.state.Load().featureFlags, 2)
		require.True(t, logger.contains("GetFlagDefinitions", "panic (string)"))
		require.False(t, logger.contains("get boom"), "the panic value can hold secrets, so only its type is logged")
	})

	t.Run("OnFlagDefinitionsReceived keeps fetched definitions", func(t *testing.T) {
		provider := &panickingFlagDefinitionCache{panicStore: true}
		provider.shouldFetch = true
		server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
		poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

		fetchWithin(t, poller)

		require.Len(t, poller.state.Load().featureFlags, 2)
		require.True(t, logger.contains("OnFlagDefinitionsReceived", "panic (string)"))
		require.False(t, logger.contains("store boom"), "the panic value can hold secrets, so only its type is logged")
	})

	t.Run("Shutdown does not stop the rest of shutdown", func(t *testing.T) {
		provider := &panickingFlagDefinitionCache{panicClose: true}
		server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
		poller, logger := newTimedCachingTestPoller(t, server.URL, provider)

		poller.shutdownCacheProvider(context.Background())

		require.True(t, logger.contains("Shutdown", "panic (string)"))
		require.False(t, logger.contains("shutdown boom"), "the panic value can hold secrets, so only its type is logged")
	})

	t.Run("the polling goroutine survives", func(t *testing.T) {
		provider := &panickingFlagDefinitionCache{panicFetch: true, panicClose: true}
		server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
		client, err := NewWithConfig("phc_test", Config{
			Endpoint:                           server.URL,
			SecretKey:                          "phs_test",
			DefaultFeatureFlagsPollingInterval: time.Hour,
			FlagDefinitionCacheProvider:        provider,
			Logger:                             &cacheProviderErrorLogger{},
		})
		require.NoError(t, err)

		value, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "cached-flag", DistinctId: "user-1", OnlyEvaluateLocally: true})
		require.NoError(t, err)
		require.Equal(t, true, value)
		require.NoError(t, client.ReloadFeatureFlags())
		require.NoError(t, client.Close())
	})
}

func TestFlagDefinitionCacheCloseDoesNotWaitAgainForACallThatAlreadyTimedOut(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, err := newStoppedFeatureFlagsPoller("test-api-key", "test-personal-key", newDefaultLogger(false),
		server.URL, http.Client{}, func() time.Duration { return time.Hour }, 10*time.Second, nil, false, provider)
	require.NoError(t, err)
	poller.cacheProviderTimeout = 500 * time.Millisecond
	poller.start()
	// The first load gives up on the stuck ShouldFetchFlagDefinitions after one timeout.
	awaitTestValue(t, poller.firstFeatureFlagRequestFinished)

	started := time.Now()
	poller.shutdownPoller(context.Background())
	elapsed := time.Since(started)

	require.Less(t, elapsed, 250*time.Millisecond, "Close waited again for a call it had already given up on")
	_, _, shutdownCalls, _ := provider.calls()
	require.Zero(t, shutdownCalls)
	provider.unblock()
	require.Eventually(t, func() bool {
		_, _, shutdownCalls, _ := provider.calls()
		return shutdownCalls == 1
	}, 5*time.Second, time.Millisecond, "Shutdown runs once the stuck call returns")
}

func TestFlagDefinitionCacheShutdownGetsItsOwnTimeoutAfterAStuckCallReturns(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	shutdownTimeLeft := make(chan time.Duration, 1)
	provider.onShutdown = func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		shutdownTimeLeft <- time.Until(deadline)
		return nil
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, err := newStoppedFeatureFlagsPoller("test-api-key", "test-personal-key", newDefaultLogger(false),
		server.URL, http.Client{}, func() time.Duration { return time.Hour }, 10*time.Second, nil, false, provider)
	require.NoError(t, err)
	poller.cacheProviderTimeout = 400 * time.Millisecond
	poller.start()
	// The first load gives up on the stuck ShouldFetchFlagDefinitions, so Close
	// doesn't wait for it again and defers Shutdown until it returns.
	awaitTestValue(t, poller.firstFeatureFlagRequestFinished)

	// The deferred Shutdown starts once the stuck call returns.
	go func() {
		time.Sleep(300 * time.Millisecond)
		provider.unblock()
	}()
	poller.shutdownPoller(context.Background())

	require.Greater(t, awaitTestValue(t, shutdownTimeLeft), 200*time.Millisecond,
		"Shutdown shared its budget with the wait for the earlier call")
}

func TestFlagDefinitionCacheShutdownWaitDoesNotShortenShutdownTimeout(t *testing.T) {
	shutdownTimeLeft := make(chan time.Duration, 1)
	provider := &fakeFlagDefinitionCache{onShutdown: func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		shutdownTimeLeft <- time.Until(deadline)
		return nil
	}}
	poller := newCachingTestPoller(t, "http://127.0.0.1", provider)
	poller.cacheProviderTimeout = 400 * time.Millisecond

	// A provider call that nobody abandoned returns before the shutdown wait ends.
	require.True(t, poller.cacheProviderCalls.acquire(time.Time{}))
	go func() {
		time.Sleep(300 * time.Millisecond)
		poller.cacheProviderCalls.release()
	}()
	poller.shutdownCacheProvider(context.Background())

	require.Greater(t, awaitTestValue(t, shutdownTimeLeft), 200*time.Millisecond,
		"Shutdown shared its timeout with the wait for the running call")
}

type shutdownContextKey struct{}

func TestFlagDefinitionCacheDeferredShutdownKeepsTheCallerContextValues(t *testing.T) {
	provider := newStuckFlagDefinitionCache(t)
	provider.stuckFetch = true
	shutdownValue := make(chan any, 1)
	provider.onShutdown = func(ctx context.Context) error {
		shutdownValue <- ctx.Value(shutdownContextKey{})
		return nil
	}
	server, _ := definitionsServer(t, serveDefinitions(cachedFlagDefinitions))
	poller, _ := newTimedCachingTestPoller(t, server.URL, provider)
	fetchWithin(t, poller)

	poller.shutdownCacheProvider(context.WithValue(context.Background(), shutdownContextKey{}, "trace-1"))
	provider.unblock()

	require.Equal(t, "trace-1", awaitTestValue(t, shutdownValue))
}

func TestFlagDefinitionCacheNoFetchWhileCaptureLanesDrainOnClose(t *testing.T) {
	fetching := make(chan struct{}, 1)
	releaseFetch := make(chan struct{})
	var releaseFetchOnce sync.Once
	unblockFetch := func() { releaseFetchOnce.Do(func() { close(releaseFetch) }) }
	provider := &fakeFlagDefinitionCache{
		shouldFetch: true,
		onShouldFetch: func(context.Context) {
			fetching <- struct{}{}
			<-releaseFetch
		},
	}

	capturing := make(chan struct{}, 1)
	releaseCapture := make(chan struct{})
	var releaseCaptureOnce sync.Once
	unblockCapture := func() { releaseCaptureOnce.Do(func() { close(releaseCapture) }) }
	var definitionsRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/flags/definitions"):
			definitionsRequests.Add(1)
			_, _ = w.Write([]byte(cachedFlagDefinitions))
		case r.URL.Path == capturePath:
			select {
			case capturing <- struct{}{}:
			default:
			}
			<-releaseCapture
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblockCapture)
	t.Cleanup(unblockFetch)

	cli, err := NewWithConfig("phc_test", Config{
		Endpoint:                           server.URL,
		SecretKey:                          "phs_test",
		Interval:                           time.Hour,
		DefaultFeatureFlagsPollingInterval: time.Hour,
		FlagDefinitionCacheProvider:        provider,
	})
	require.NoError(t, err)
	awaitTestValue(t, fetching)
	require.NoError(t, cli.Enqueue(Capture{DistinctId: "user-1", Event: "event"}))

	closed := make(chan error, 1)
	go func() { closed <- cli.Close() }()
	// Close is now draining the analytics lane.
	awaitTestValue(t, capturing)

	unblockFetch()
	awaitTestValue(t, cli.(*client).featureFlagsPoller.firstFeatureFlagRequestFinished)
	require.Zero(t, definitionsRequests.Load(), "a flag definitions fetch started after Close began")

	unblockCapture()
	require.NoError(t, awaitTestValue(t, closed))
}
