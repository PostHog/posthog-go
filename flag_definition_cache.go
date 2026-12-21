package posthog

import (
	"context"
	"encoding/json"
)

// FlagDefinitionCacheProvider shares feature flag definitions between SDK
// instances through an external cache such as Redis. Definition data is opaque:
// providers store and return it unchanged; the SDK validates and interprets it.
// Without a SecretKey, SDK instances only read the cache and never consult the
// fetch decision or publish definitions. Instances with a SecretKey consult the
// fetch decision and publish definitions after an elected fetch.
// Implementations should honor context cancellation so polling and resource
// cleanup can finish promptly. The SDK calls one method at a time and waits up
// to 10 seconds for each call. After that it stops waiting and treats the call as
// failed: a fetch decision falls back to fetching from PostHog, a read counts as
// a cache miss, and a failed store or Shutdown is logged. A panic in any method
// is recovered, logged, and treated the same way. While a call the SDK stopped
// waiting for is still running, later calls are skipped and fail the same way.
//
// EXPERIMENTAL: this interface may change in a minor version bump.
type FlagDefinitionCacheProvider interface {
	// GetFlagDefinitions returns the cached JSON, or nil when nothing is cached.
	GetFlagDefinitions(ctx context.Context) (json.RawMessage, error)

	// ShouldFetchFlagDefinitions reports whether this instance should fetch
	// definitions from PostHog on this poll. Only instances with a SecretKey call
	// this method, so cache-only readers cannot acquire a fetch lease.
	ShouldFetchFlagDefinitions(ctx context.Context) (bool, error)

	// OnFlagDefinitionsReceived stores the JSON fetched from PostHog unchanged.
	OnFlagDefinitionsReceived(ctx context.Context, data json.RawMessage) error

	// Shutdown releases any resources held by the provider, such as a lock
	// acquired by ShouldFetchFlagDefinitions. It runs after active provider calls
	// finish, at most once, and no other method is called after it. Shutdown
	// gets its own 10-second limit; when it runs during Close, the caller's
	// deadline also caps it. Close waits for a running call only until that
	// call's own 10 seconds are up; once a call has used them, Close doesn't
	// wait for it: Shutdown runs once that call returns, and never if it
	// doesn't. That later Shutdown keeps the caller's context values but not its
	// deadline, so it gets the full 10 seconds. If client shutdown times out,
	// cleanup may complete after Close or CloseWithContext returns; Shutdown
	// then gets its own 10-second context instead of the expired one.
	Shutdown(ctx context.Context) error
}
