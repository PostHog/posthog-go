package posthog

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

var headerTokenPattern = regexp.MustCompile(`^[\x21-\x7e]+$`)

// CompressionMode specifies the compression algorithm for batch payloads.
type CompressionMode uint8

const (
	// CompressionNone disables compression (default).
	CompressionNone CompressionMode = 0
	// CompressionGzip enables GZIP compression for batch payloads.
	CompressionGzip CompressionMode = 1
	// CompressionZstd enables Zstandard compression.
	CompressionZstd CompressionMode = 2
	// CompressionDeflate enables zlib (RFC 1950) compression, sent as
	// Content-Encoding: deflate.
	CompressionDeflate CompressionMode = 3
	// CompressionBrotli enables Brotli compression, sent as
	// Content-Encoding: br.
	CompressionBrotli CompressionMode = 4
)

// String returns a human-readable codec name for config validation errors and
// debug logs ("none", "gzip", "zstd", "deflate", or "brotli"). On the wire,
// Content-Encoding uses "gzip", "zstd", "deflate", or "br".
func (m CompressionMode) String() string {
	switch m {
	case CompressionNone:
		return "none"
	case CompressionGzip:
		return "gzip"
	case CompressionZstd:
		return "zstd"
	case CompressionDeflate:
		return "deflate"
	case CompressionBrotli:
		return "brotli"
	default:
		return fmt.Sprintf("CompressionMode(%d)", uint8(m))
	}
}

// Config carries configuration options used when constructing a Client with NewWithConfig.
//
// Each exported field's zero value is either meaningful or replaced by the
// default documented on that field.
type Config struct {

	// Endpoint is the PostHog API host used for event ingestion and feature flag requests.
	// If empty, it defaults to DefaultEndpoint ("https://us.i.posthog.com").
	// Use "https://eu.i.posthog.com" for EU Cloud.
	Endpoint string

	// SecretKey is the credential used to fetch local feature flag definitions,
	// remote config payloads, and lower-latency flag APIs. It accepts either a Personal
	// API Key (phx_...) or a Project Secret API Key (phs_...). Local evaluation can
	// also fetch definitions with WorkloadIdentity, or use definitions from
	// FlagDefinitionCacheProvider, without this key. Without any of them, feature
	// flag methods fall back to the /flags endpoint unless the method requires
	// local-only behavior. When both SecretKey and PersonalApiKey
	// are set, SecretKey takes precedence. Client.Emails uses it too, which needs
	// a Project Secret API Key with the transactional_email:write scope to send,
	// and transactional_email:read or transactional_email:write for Get.
	// Whenever it is set, the client polls flag definitions with it, so give
	// the key the feature flag read scope too, or each poll logs an error.
	// See https://posthog.com/docs/api/overview for how to create these keys.
	SecretKey string

	// PersonalApiKey is a deprecated alias for SecretKey. It is still honored for
	// backwards compatibility but SecretKey is preferred.
	//
	// Deprecated: use SecretKey instead.
	PersonalApiKey string

	// WorkloadIdentity, when set, makes local evaluation fetch flag definitions
	// with a short-lived PostHog token that the SDK gets by exchanging the
	// platform's OIDC token, so the app needs no long-lived key for them. It
	// cannot be combined with SecretKey or PersonalApiKey. Event capture and
	// remote flag evaluation keep using the project API key. A failed exchange
	// never stops flag evaluation: the SDK keeps the definitions it has and
	// retries. See WorkloadIdentity.
	WorkloadIdentity *WorkloadIdentity

	// Disabled makes NewWithConfig return a client that starts disabled: it
	// sends nothing, its methods return default values and ErrSDKDisabled,
	// and it loads no feature flag definitions. Use it in tests, local
	// development, or to keep a client off until it may send, such as until
	// user consent. With a valid project API key, Disabler.Enable turns it on
	// and starts what NewWithConfig skipped.
	Disabled bool

	// DisableGeoIP controls whether event and feature flag requests include
	// $geoip_disable/geoip_disable. Nil defaults to true because this SDK usually
	// runs server-side. Set Ptr(false) (or pass $geoip_disable: false in event
	// Properties) and set $ip to geolocate from a client IP. Setting $ip alone
	// still skips GeoIP while DisableGeoIP is true. On events it is a default:
	// a $geoip_disable value in the event, RequestContext, or SuperProperties wins.
	DisableGeoIP *bool

	// IsServer controls whether events include the $is_server property.
	//
	// Defaults to true: nil is treated as true because posthog-go usually runs
	// server-side, and $is_server lets PostHog identify server-side events.
	//
	// Set Ptr(false) when using posthog-go as a CLI or client so the event is
	// not flagged as server-side and the device OS is attributed normally. When
	// resolved to false, the SDK does not add $is_server. Like DisableGeoIP, it
	// is a default: a $is_server value in the event, the RequestContext or
	// SuperProperties wins.
	//
	//	// CLI/client usage
	//	config := posthog.Config{IsServer: posthog.Ptr(false)}
	IsServer *bool

	// Interval is the flush interval for queued messages. Messages are sent when
	// BatchSize is reached or when this timer fires. If zero, it defaults to
	// DefaultInterval.
	Interval time.Duration

	// DefaultFeatureFlagsPollingInterval is the interval for reloading local feature
	// flag definitions when SecretKey, WorkloadIdentity, or
	// FlagDefinitionCacheProvider is configured.
	// If zero, it defaults to DefaultFeatureFlagsPollingInterval (30s). Any other
	// value below 5s, including a negative one, is raised to 5s with a warning.
	// Use DisableFeatureFlagsPolling to turn automatic polling off.
	DefaultFeatureFlagsPollingInterval time.Duration

	// DisableFeatureFlagsPolling turns off automatic reloading of local feature
	// flag definitions. Definitions are still loaded once at startup and by
	// ReloadFeatureFlags or ReloadFeatureFlagsWithContext, and local evaluation
	// keeps working. A warning is logged at startup when it is set. If the
	// startup load fails, flag reads retry it in the background with an
	// exponential backoff (5s, doubling, at most 60s) until a load succeeds.
	// It overrides DefaultFeatureFlagsPollingInterval and
	// NextFeatureFlagsPollingTick.
	DisableFeatureFlagsPolling bool

	// FeatureFlagRequestTimeout is the timeout for /flags evaluation and local
	// flag definition polling HTTP requests. If zero, it defaults to
	// DefaultFeatureFlagRequestTimeout (3s). GetRemoteConfigPayload uses
	// BatchUploadTimeout instead.
	FeatureFlagRequestTimeout time.Duration

	// FeatureFlagRequestMaxRetries is the maximum number of retries after a transient
	// network error on /flags requests. If nil, it defaults to 1. Set to 0 to disable.
	FeatureFlagRequestMaxRetries *int

	// NextFeatureFlagsPollingTick optionally calculates the next local feature flag
	// polling delay. When set, it overrides DefaultFeatureFlagsPollingInterval,
	// unless polling is disabled. A delay below 5s is raised to 5s, with a
	// warning logged the first time.
	NextFeatureFlagsPollingTick func() time.Duration

	// FlagDefinitionCacheProvider shares local evaluation flag definitions with other
	// SDK instances through an external cache. Without SecretKey or
	// WorkloadIdentity, instances read cached definitions for local evaluation
	// without consulting the provider's fetch decision or publishing. Fetching
	// definitions from PostHog requires SecretKey or WorkloadIdentity.
	// See https://posthog.com/docs/feature-flags/local-evaluation/distributed-environments
	// for guidance.
	//
	// EXPERIMENTAL: this API may change in a minor version bump.
	FlagDefinitionCacheProvider FlagDefinitionCacheProvider

	// HistoricalMigration marks captured batches as historical migration traffic.
	// See https://posthog.com/docs/migrate for migration guidance.
	HistoricalMigration bool

	// Transport is the HTTP transport used by the client. Set it to customize
	// low-level request behavior such as connection pooling or proxies. If nil,
	// the client uses a clone of http.DefaultTransport with SDK defaults.
	//
	// Capture requests follow only same-origin 307 and 308 redirects, up to 5 times.
	// Other redirects fail the batch without retrying and report a *CaptureRequestError.
	Transport http.RoundTripper

	// Logger receives informational, warning, and error messages from background
	// operations. If nil, the client logs to os.Stderr with the standard logger.
	Logger Logger

	// SuperProperties are added to the event properties of every Capture,
	// Exception, Identify, Alias and GroupIdentify event. They are useful for
	// common metadata like service name or app version. They never go into the
	// $set or $group_set person and group properties.
	//
	// They fill in before BeforeSend, only for keys that the event and the
	// request context left unset. A key with a nil value counts as set. $set,
	// $set_once, $groups and $group_set fill one level deep when both values are
	// maps. BeforeSend sees the filled values and can change or remove them. On
	// Identify, Alias and GroupIdentify they fill EventProperties. A
	// $process_person_profile in them never reaches an identify-style event;
	// see Options.
	SuperProperties Properties

	// DefaultEventProperties is the old name of SuperProperties. When both are
	// set they are merged, and SuperProperties wins key by key.
	//
	// Deprecated: use SuperProperties.
	DefaultEventProperties Properties

	// SuperOptions are added to the options of every Capture, Exception,
	// Identify, Alias and GroupIdentify event, such as process_person_profile or
	// cookieless_mode. They never set process_person_profile on an
	// identify-style event whose distinct ID the SDK did not generate; see
	// Options.
	//
	// They fill in before BeforeSend, only for options that the event and the
	// request context left missing or nil. BeforeSend sees the filled options and
	// can change them. Set an option to false on the event to turn a default off.
	// They win over the personless default.
	SuperOptions Options

	// DefaultEventOptions is the old name of SuperOptions. When both are set they
	// are merged, and SuperOptions wins key by key. A nil option in SuperOptions
	// counts as unset.
	//
	// Deprecated: use SuperOptions.
	DefaultEventOptions Options

	// Callback receives success or failure notifications for messages sent to the
	// PostHog capture API. The message for an Alias does not include its
	// EventProperties or the SuperProperties filled into them.
	Callback Callback

	// BeforeSend is called after SDK enrichment and before messages are serialized.
	// Return the message to send a modified version, or nil to drop it.
	//
	// The hook sees the event's own values and the values filled from
	// RequestContext, SuperProperties, SuperOptions, the
	// process_person_profile option the SDK sets on identify-style and
	// personless events, and the SDK: $is_server, $geoip_disable, system
	// context and feature flag properties. The SDK fills only keys the caller
	// left unset. Its changes are final. To change an option, set it in Options.
	BeforeSend BeforeSendFunc

	// BatchSize is the maximum number of messages sent in one batch API call.
	// Messages are sent when BatchSize is reached or when Interval fires. If zero,
	// it defaults to DefaultBatchSize. MaxBatchBytes targets the combined event size.
	BatchSize int

	// MaxEventBytes optionally caps the serialized size of a single event. A
	// larger event is rejected through Callback.Failure with ErrMessageTooBig
	// rather than being sent. Zero disables the SDK's per-event cap. Backend
	// request limits still apply; events processed within those limits can be
	// rejected individually.
	MaxEventBytes int

	// MaxBatchBytes bounds the combined serialized size of the events in one
	// capture request, independently of BatchSize, which bounds event count. A
	// batch is flushed early when the next event would exceed it. The request
	// envelope adds a small fixed overhead on top, so it is a target rather than
	// a hard wire limit. An event larger than MaxBatchBytes is sent alone.
	// When MaxEventBytes is set, MaxBatchBytes must be at least MaxEventBytes.
	// If zero, it defaults to DefaultMaxBatchBytes.
	MaxBatchBytes int

	// CaptureAICompression selects the compression mode for EnqueueAI request
	// bodies, independently of Compression. If zero, AI bodies are sent
	// uncompressed. CompressionZstd is a good choice: AI events are large JSON.
	CaptureAICompression CompressionMode

	// CaptureAIMaxEventBytes is the largest AI event that EnqueueAI sends with
	// its content, measured as capture measures it: the serialized event
	// properties, in decimal bytes. The SDK checks the whole serialized event,
	// so it allows 64 KiB more for the event's other fields. A larger event is
	// sent without $ai_input, $ai_output, $ai_output_choices, $ai_input_state,
	// $ai_output_state and $ai_tools, and Callback.Success reports it as
	// delivered; it fails with ErrMessageTooBig only when it is still over the
	// limit without them. If zero, the limit is 12000000 bytes until capture
	// states the cap for your project, then that cap. When set, it is used
	// until capture states a cap, and after that the smaller of the two
	// applies, so a value above your project's cap is lowered to it and logged
	// once. The range is 1 to 48000000.
	CaptureAIMaxEventBytes int

	// CaptureAIBatchUploadTimeout is the timeout for uploading one AI batch. AI
	// events are far larger than analytics events, so the lane gets its own
	// budget. If zero, it defaults to DefaultCaptureAIBatchUploadTimeout.
	CaptureAIBatchUploadTimeout time.Duration

	// CaptureAIMaxQueueSize is the maximum number of AI messages buffered in
	// memory. It is lower than MaxQueueSize by default because AI events can be
	// multi-megabyte, so the same count would pin far more memory. If zero, it
	// defaults to DefaultCaptureAIMaxQueueSize.
	CaptureAIMaxQueueSize int

	// MaxQueueSize is the maximum number of messages buffered in memory waiting to
	// be batched and sent. If zero, it defaults to DefaultMaxQueueSize. It is
	// clamped up to BatchSize so the queue can always hold at least one full batch.
	//
	// When the queue is full, Enqueue drops the newest message rather than blocking
	// the caller and returns ErrQueueFull (the drop is not reported via
	// Callback.Failure). Bulk or backfill workloads that enqueue faster than the
	// client can upload should check the error returned by Enqueue for ErrQueueFull
	// and throttle or retry (or raise MaxQueueSize), otherwise events are dropped,
	// not delayed.
	MaxQueueSize int

	// Verbose enables debug logging through Logger. In v2 it logs batch counts
	// and sizes rather than full event payloads.
	Verbose bool

	// RetryAfter returns the delay before retrying a failed batch upload. The int
	// argument is the retry attempt number. If nil, the SDK uses DefaultBackoff's
	// policy (with ±25% jitter), capped at MaxRetryBackoff. A custom RetryAfter
	// is used as given, with no jitter added.
	RetryAfter func(int) time.Duration

	// MaxRetries is the maximum number of retries after the first send attempt.
	// It must be in [0,9]. If nil, it defaults to 3 retries (4 total attempts).
	// Capture retries HTTP 404, 408, 429, 500, 502, 503, 504, and network errors.
	// HTTP 402 (billing limits) and other 4xx/5xx statuses are terminal.
	MaxRetries *int

	// MaxRetryBackoff caps how long a single retry waits. It bounds the default
	// exponential backoff and clamps a server Retry-After to the same value, so
	// a large or hostile header cannot park a batch. If zero, it defaults to
	// DefaultMaxRetryBackoff. A custom RetryAfter is used as given.
	MaxRetryBackoff time.Duration

	// ShutdownTimeout is the maximum time Close waits for in-flight messages to be
	// sent. If zero or negative, Close waits indefinitely for backward compatibility.
	ShutdownTimeout time.Duration

	// BatchUploadTimeout is the timeout for uploading one batch to the capture
	// endpoint. If zero, it defaults to DefaultBatchUploadTimeout.
	BatchUploadTimeout time.Duration

	// BatchSubmitTimeout is the maximum time to wait when submitting a batch to the
	// worker pool while its queue is full. If zero, it defaults to
	// DefaultBatchSubmitTimeout. Set a negative duration for non-blocking behavior
	// that drops immediately when the queue is full.
	BatchSubmitTimeout time.Duration

	// MaxEnqueuedRequests is the maximum number of batches waiting for upload.
	// When the queue is full, new batches are dropped and the failure callback is
	// invoked. If zero, it defaults to DefaultMaxEnqueuedRequests.
	MaxEnqueuedRequests int

	// Compression selects the compression mode for analytics batch payloads
	// (CompressionNone, CompressionGzip, CompressionZstd, CompressionDeflate, or
	// CompressionBrotli) and sets the matching Content-Encoding header. If zero,
	// it defaults to CompressionNone. If the codec fails at runtime, the batch
	// is still sent uncompressed.
	Compression CompressionMode

	// AppHost is the PostHog app host that Client.Emails sends to, such as
	// https://posthog.example.com for a self-hosted instance. If empty, a
	// PostHog Cloud Endpoint maps to its region's app host, us.posthog.com or
	// eu.posthog.com. Any other Endpoint may be a reverse proxy for ingestion,
	// so email requests never go there: without AppHost, they fail with the
	// code missing_app_host. Set it when Endpoint is a reverse proxy or a
	// self-hosted PostHog; a self-hosted PostHog needs a version from
	// 2026-11-18 or later. It must use https unless AllowInsecureAppHost is
	// set. When AppHost is set, every request that carries SecretKey goes to
	// it: email requests, flag definitions for local evaluation, and remote
	// config payloads, so a proxy at Endpoint never sees SecretKey. Without
	// AppHost, flag requests use Endpoint.
	AppHost string

	// AllowInsecureAppHost lets Client.Emails send to an http AppHost, such as
	// http://localhost:8010 during local development, and upload attachments
	// to an http file storage URL. Email requests carry SecretKey and the
	// email itself, so over http both travel unencrypted. It also allows an
	// http WorkloadIdentity exchange host, which receives the platform's OIDC
	// token.
	AllowInsecureAppHost bool

	// EmailRequestTimeout is the timeout of each Client.Emails request to
	// PostHog. If zero, it defaults to DefaultEmailRequestTimeout, 15 seconds.
	// Each retry gets its own timeout. Uploading
	// an attachment to file storage isn't such a request: each upload may take
	// up to 15 minutes, the life of its upload URL. Bound a whole Send with
	// its context.
	EmailRequestTimeout time.Duration

	// EmailRequestMaxRetries is the number of retries of a Client.Emails
	// request after its first attempt, and of each attachment upload, 0 to 9.
	// If nil, it defaults to DefaultEmailRequestMaxRetries, 2. Set Ptr(0) when a
	// job runner already retries the send, and pass an IdempotencyKey that
	// names the email.
	EmailRequestMaxRetries *int

	// MigratedFrom names the email provider your sends moved from, such as
	// "resend". Client.Emails sends it as the X-PostHog-Migrated-From header.
	MigratedFrom string

	// A function called by the client to get the current time, `time.Now` is
	// used by default.
	// This field is not exported and only exposed internally to control concurrency.
	now func() time.Time

	// maxAttempts is a maximum numbers we try to send data to capture endpoint, must be in range [1,10].
	maxAttempts int

	// minFeatureFlagsPollingInterval is the floor for local flag polling delays.
	// Unexported so tests can poll faster; zero means the 5s minimum.
	minFeatureFlagsPollingInterval time.Duration
}

// featureFlagsPollTick returns the local flag polling delay function with the
// minimum applied, or nil when automatic polling is disabled.
func (c Config) featureFlagsPollTick() func() time.Duration {
	if c.DisableFeatureFlagsPolling {
		return nil
	}
	if c.NextFeatureFlagsPollingTick == nil {
		interval := c.DefaultFeatureFlagsPollingInterval
		return func() time.Duration { return interval }
	}
	next, floor, logger := c.NextFeatureFlagsPollingTick, c.minFeatureFlagsPollingInterval, c.Logger
	var warned atomic.Bool
	return func() time.Duration {
		d := next()
		if d >= floor {
			return d
		}
		if !warned.Swap(true) {
			logger.Warnf("[FEATURE FLAGS] NextFeatureFlagsPollingTick returned %s, below the minimum, raised to %s", d, floor)
		}
		return floor
	}
}

// GetDisableGeoIP instructs the client to set $geoip_disable on event properties or feature flag requests.
// It is on by default as Go is mainly used on server side and to be compatible with posthog-python.
func (c Config) GetDisableGeoIP() bool {
	return c.DisableGeoIP == nil || *c.DisableGeoIP
}

// GetIsServer reports whether events should include the $is_server property.
// It is on by default because posthog-go is mainly used server-side; set
// Config.IsServer to Ptr(false) for CLI/client usage to omit $is_server.
func (c Config) GetIsServer() bool {
	return c.IsServer == nil || *c.IsServer
}

const (
	// SDKName is the library identifier sent in event metadata.
	SDKName = "posthog-go"

	// DefaultEndpoint is the default PostHog API host used when Config.Endpoint is empty.
	DefaultEndpoint = "https://us.i.posthog.com"

	// DefaultInterval is the default flush interval used when Config.Interval is zero.
	DefaultInterval = 5 * time.Second

	// DefaultFeatureFlagsPollingInterval is the default local feature flag reload interval.
	DefaultFeatureFlagsPollingInterval = 30 * time.Second

	// minFeatureFlagsPollingInterval is the shortest local feature flag polling delay.
	minFeatureFlagsPollingInterval = 5 * time.Second

	// DefaultFeatureFlagRequestTimeout is the default timeout for feature flag requests.
	DefaultFeatureFlagRequestTimeout = 3 * time.Second

	// DefaultBatchSize is the default batch size used when Config.BatchSize is zero.
	DefaultBatchSize = 100

	// DefaultMaxAttempts is the total number of capture delivery attempts (1
	// initial + retries) used when Config.MaxRetries is unset or out of range.
	// Chosen to match the cross-SDK capture parity standard (posthog-rs
	// defaults to the same envelope).
	DefaultMaxAttempts = 4

	// DefaultBatchUploadTimeout is the default timeout for uploading batched
	// events to the capture endpoint.
	DefaultBatchUploadTimeout = 10 * time.Second

	// DefaultBatchSubmitTimeout is the default timeout for submitting batches
	// to the worker pool when the queue is full. This allows workers time to
	// complete during transient latency spikes, reducing unnecessary data loss.
	DefaultBatchSubmitTimeout = 100 * time.Millisecond

	// DefaultMaxEnqueuedRequests is the default maximum number of batches that
	// can be queued for sending.
	DefaultMaxEnqueuedRequests = 1000

	// DefaultMaxBatchBytes is the default maximum serialized size of one capture
	// request, used when Config.MaxBatchBytes is zero.
	DefaultMaxBatchBytes = 500000

	// DefaultCaptureAIBatchUploadTimeout is the default AI-lane upload timeout,
	// used when Config.CaptureAIBatchUploadTimeout is zero. Larger than
	// DefaultBatchUploadTimeout because AI batches are far bigger.
	DefaultCaptureAIBatchUploadTimeout = 30 * time.Second

	// DefaultCaptureAIMaxQueueSize is the default AI-lane queue capacity, used
	// when Config.CaptureAIMaxQueueSize is zero. Lower than DefaultMaxQueueSize
	// because AI events can be multi-megabyte.
	DefaultCaptureAIMaxQueueSize = 1000

	// DefaultMaxQueueSize is the default in-memory message queue capacity used when
	// Config.MaxQueueSize is zero. It matches the posthog-python, posthog-rs, and
	// posthog-node defaults so backend SDKs behave consistently under bursty load.
	DefaultMaxQueueSize = 10000

	// DefaultEmailRequestTimeout is the default timeout of each Client.Emails request.
	DefaultEmailRequestTimeout = 15 * time.Second

	// DefaultEmailRequestMaxRetries is the default number of retries of a
	// Client.Emails request after its first attempt.
	DefaultEmailRequestMaxRetries = 2
)

func (c *Config) normalize() {
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	c.SecretKey = strings.TrimSpace(c.SecretKey)
	c.PersonalApiKey = strings.TrimSpace(c.PersonalApiKey)
	c.AppHost = strings.TrimSpace(c.AppHost)
}

// effectiveSecretKey prefers SecretKey and falls back to the deprecated PersonalApiKey.
func (c *Config) effectiveSecretKey() string {
	if c.SecretKey != "" {
		return c.SecretKey
	}
	return c.PersonalApiKey
}

// secretKeyHost returns the host for requests that carry the secret key. An
// explicit AppHost is the trusted PostHog host, while Endpoint may be a
// reverse proxy for ingestion.
func (c *Config) secretKeyHost() string {
	if c.AppHost == "" {
		return c.Endpoint
	}
	return resolveEmailAppHost(c.Endpoint, c.AppHost)
}

// secretKeyHTTPClient returns the client for requests that carry the secret
// key. With an AppHost set, it refuses redirects: Go resends Authorization to a
// subdomain, such as an Endpoint proxy under the AppHost domain.
func secretKeyHTTPClient(c Config, base http.Client) http.Client {
	if c.AppHost != "" {
		base.CheckRedirect = keepSecretKeyAndMethodOnRedirect
	}
	return base
}

// Validate verifies that fields that don't have zero-values are set to valid values,
// returns an error describing the problem if a field was invalid.
func (c *Config) Validate() error {
	c.normalize()

	if c.Interval < 0 {
		return ConfigError{
			Reason: "negative time intervals are not supported",
			Field:  "Interval",
			Value:  c.Interval,
		}
	}

	if c.BatchSize < 0 {
		return ConfigError{
			Reason: "negative batch sizes are not supported",
			Field:  "BatchSize",
			Value:  c.BatchSize,
		}
	}

	if c.MaxQueueSize < 0 {
		return ConfigError{
			Reason: "negative queue sizes are not supported",
			Field:  "MaxQueueSize",
			Value:  c.MaxQueueSize,
		}
	}

	if _, err := url.Parse(c.Endpoint); err != nil {
		return ConfigError{
			Reason: "invalid endpoint",
			Field:  "Endpoint",
			Value:  c.Endpoint,
		}
	}

	if c.MaxRetries != nil && (*c.MaxRetries < 0 || *c.MaxRetries > 9) {
		return ConfigError{
			Reason: "max retries out of range [0,9]",
			Field:  "MaxRetries",
			Value:  *c.MaxRetries,
		}
	}

	if c.FeatureFlagRequestMaxRetries != nil && (*c.FeatureFlagRequestMaxRetries < 0 || *c.FeatureFlagRequestMaxRetries > 9) {
		return ConfigError{
			Reason: "feature flag request max retries out of range [0,9]",
			Field:  "FeatureFlagRequestMaxRetries",
			Value:  *c.FeatureFlagRequestMaxRetries,
		}
	}

	// Both lanes compress independently, so both settings are checked here: an
	// unvalidated codec fails inside compressBody on every upload, silently
	// losing that lane's events without ever making a request.
	for _, m := range []struct {
		field string
		mode  CompressionMode
	}{
		{"Compression", c.Compression},
		{"CaptureAICompression", c.CaptureAICompression},
	} {
		switch m.mode {
		case CompressionNone, CompressionGzip, CompressionZstd, CompressionDeflate, CompressionBrotli:
			// All codecs the capture endpoint decodes.
		default:
			return ConfigError{
				Reason: "invalid compression mode",
				Field:  m.field,
				Value:  m.mode,
			}
		}
	}

	// Negative values are a caller mistake, not a request for the default: only
	// zero selects one.
	for _, f := range []struct {
		field string
		value int
	}{
		{"MaxEventBytes", c.MaxEventBytes},
		{"MaxBatchBytes", c.MaxBatchBytes},
		{"MaxQueueSize", c.MaxQueueSize},
		{"CaptureAIMaxQueueSize", c.CaptureAIMaxQueueSize},
		{"CaptureAIMaxEventBytes", c.CaptureAIMaxEventBytes},
	} {
		if f.value < 0 {
			return ConfigError{Reason: "must not be negative", Field: f.field, Value: f.value}
		}
	}
	for _, f := range []struct {
		field string
		value time.Duration
	}{
		{"MaxRetryBackoff", c.MaxRetryBackoff},
		{"BatchUploadTimeout", c.BatchUploadTimeout},
		{"CaptureAIBatchUploadTimeout", c.CaptureAIBatchUploadTimeout},
	} {
		if f.value < 0 {
			return ConfigError{Reason: "must not be negative", Field: f.field, Value: f.value}
		}
	}

	if c.CaptureAIMaxEventBytes > aiEventCapCeiling {
		return ConfigError{
			Reason: "must not exceed 48000000",
			Field:  "CaptureAIMaxEventBytes",
			Value:  c.CaptureAIMaxEventBytes,
		}
	}

	// A capped event must fit in one request, so the per-event ceiling cannot
	// exceed the request ceiling -- otherwise an event between the two is
	// accepted and then sent alone in a request that breaks MaxBatchBytes.
	// Compares effective values because makeConfig applies defaults after this.
	maxEventBytes, maxBatchBytes := c.MaxEventBytes, c.MaxBatchBytes
	if maxBatchBytes <= 0 {
		maxBatchBytes = DefaultMaxBatchBytes
	}
	if maxEventBytes > 0 && maxBatchBytes < maxEventBytes {
		return ConfigError{
			Reason: "MaxBatchBytes must be at least MaxEventBytes so a single event fits in one request",
			Field:  "MaxBatchBytes",
			Value:  maxBatchBytes,
		}
	}

	if err := c.validateWorkloadIdentity(); err != nil {
		return err
	}

	return c.validateEmailOptions()
}

func (c *Config) validateWorkloadIdentity() error {
	w := c.WorkloadIdentity
	if w == nil {
		return nil
	}
	if c.SecretKey != "" || c.PersonalApiKey != "" {
		return ConfigError{
			Reason: "set either WorkloadIdentity or SecretKey (PersonalApiKey) to fetch flag definitions, not both",
			Field:  "WorkloadIdentity",
			Value:  "set together with a secret key",
		}
	}
	if w.ProjectID <= 0 {
		return ConfigError{
			Reason: "workload identity needs the ID of the PostHog project",
			Field:  "WorkloadIdentity.ProjectID",
			Value:  w.ProjectID,
		}
	}
	if w.SubjectToken == nil {
		return ConfigError{
			Reason: "workload identity needs a SubjectToken source, such as FileSubjectToken or GCPSubjectToken",
			Field:  "WorkloadIdentity.SubjectToken",
			Value:  nil,
		}
	}

	configured, field := c.configuredWorkloadExchangeHost()
	if configured == "" {
		if c.workloadExchangeHost() == "" {
			return ConfigError{
				Reason: "set the exchange host: it can only be derived from an exact PostHog Cloud Endpoint or from AppHost",
				Field:  "WorkloadIdentity.ExchangeHost",
				Value:  w.ExchangeHost,
			}
		}
		return nil
	}

	// The configured value is validated before PostHog Cloud mapping, because
	// mapping would silently drop credentials, a query or a fragment and
	// change the audience.
	u, err := url.Parse(configured)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(configured, "#") {
		return ConfigError{
			Reason: "exchange host must be an http or https origin, without a path, credentials, query, or fragment",
			Field:  field,
			Value:  redactURLCredentials(configured),
		}
	}
	if u.Scheme == "http" && !c.AllowInsecureAppHost {
		return ConfigError{
			Reason: "exchange host must use https, or set AllowInsecureAppHost for local development",
			Field:  field,
			Value:  configured,
		}
	}
	return nil
}

// configuredWorkloadExchangeHost returns the caller-set value the exchange
// host comes from, without trailing slashes, and the name of its setting:
// ExchangeHost, or AppHost when ExchangeHost is empty. Both are empty when
// neither is set.
func (c *Config) configuredWorkloadExchangeHost() (value, field string) {
	if value = strings.TrimSpace(c.WorkloadIdentity.ExchangeHost); value != "" {
		return strings.TrimRight(value, "/"), "WorkloadIdentity.ExchangeHost"
	}
	if value = strings.TrimSpace(c.AppHost); value != "" {
		return strings.TrimRight(value, "/"), "AppHost"
	}
	return "", ""
}

// workloadExchangeHost returns the app host that exchanges workload tokens.
// It is also the audience of the OIDC token, because PostHog requires the
// token's audience to be its site URL. Without ExchangeHost or AppHost, it
// comes from the Endpoint only when that is exactly a PostHog Cloud origin, so
// an Endpoint with credentials, a query or a fragment is never mapped.
func (c *Config) workloadExchangeHost() string {
	if configured, _ := c.configuredWorkloadExchangeHost(); configured != "" {
		if cloud, ok := cloudAppHosts[canonicalHTTPSOrigin(configured)]; ok {
			return cloud
		}
		return configured
	}

	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	if !isExactCloudOrigin(endpoint) {
		return ""
	}
	return cloudAppHosts[canonicalHTTPSOrigin(endpoint)]
}

// isExactCloudOrigin reports whether raw is a PostHog Cloud origin with no
// credentials, query or fragment. A trailing slash and port 443 are allowed.
func isExactCloudOrigin(raw string) bool {
	if strings.Contains(raw, "#") {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery {
		return false
	}
	_, ok := cloudAppHosts[canonicalHTTPSOrigin(raw)]
	return ok
}

// redactURLCredentials returns raw with any credentials replaced, so a
// configuration error never carries a password or token.
func redactURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(an exchange host that is not a valid URL)"
	}
	if u.User != nil {
		u.User = url.User("REDACTED")
	}
	return u.String()
}

func (c *Config) validateEmailOptions() error {
	if c.AppHost != "" {
		if u, err := url.Parse(c.AppHost); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return ConfigError{
				Reason: "app host must be an http or https URL",
				Field:  "AppHost",
				Value:  c.AppHost,
			}
		} else if u.Scheme == "http" && !c.AllowInsecureAppHost {
			return ConfigError{
				Reason: "app host must use https, or set AllowInsecureAppHost for local development",
				Field:  "AppHost",
				Value:  c.AppHost,
			}
		}
	}

	if c.EmailRequestTimeout < 0 {
		return ConfigError{
			Reason: "negative email request timeouts are not supported",
			Field:  "EmailRequestTimeout",
			Value:  c.EmailRequestTimeout,
		}
	}

	if c.EmailRequestMaxRetries != nil && (*c.EmailRequestMaxRetries < 0 || *c.EmailRequestMaxRetries > maxEmailRetries) {
		return ConfigError{
			Reason: "email request max retries out of range [0,9]",
			Field:  "EmailRequestMaxRetries",
			Value:  *c.EmailRequestMaxRetries,
		}
	}

	if c.MigratedFrom != "" && !headerTokenPattern.MatchString(c.MigratedFrom) {
		return ConfigError{
			Reason: "migrated from must be visible ASCII characters, such as resend",
			Field:  "MigratedFrom",
			Value:  c.MigratedFrom,
		}
	}

	return nil
}

// Given a config object as argument the function will set all zero-values to
// their defaults and return the modified object.
func makeConfig(c Config) Config {
	c.normalize()

	if len(c.SuperProperties) > 0 {
		// A new map, so neither of the caller's maps changes.
		merged := Properties{}
		for key, value := range c.DefaultEventProperties {
			merged[key] = value
		}
		for key, value := range c.SuperProperties {
			merged[key] = value
		}
		c.DefaultEventProperties = merged
	}

	if len(c.SuperOptions) > 0 {
		// A new map, so neither of the caller's maps changes.
		c.DefaultEventOptions = fillOptions(nil, c.SuperOptions, c.DefaultEventOptions)
	}

	if len(c.Endpoint) == 0 {
		c.Endpoint = DefaultEndpoint
	}

	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}

	if c.FeatureFlagRequestTimeout == 0 {
		c.FeatureFlagRequestTimeout = DefaultFeatureFlagRequestTimeout
	}

	// Note: c.Transport == nil is handled by makeHttpClient() which clones
	// DefaultTransport with tuned connection pool settings

	if c.Logger == nil {
		c.Logger = newDefaultLogger(c.Verbose)
	}

	if c.minFeatureFlagsPollingInterval == 0 {
		c.minFeatureFlagsPollingInterval = minFeatureFlagsPollingInterval
	}
	if c.DefaultFeatureFlagsPollingInterval == 0 {
		c.DefaultFeatureFlagsPollingInterval = DefaultFeatureFlagsPollingInterval
	} else if !c.DisableFeatureFlagsPolling && c.NextFeatureFlagsPollingTick == nil &&
		c.DefaultFeatureFlagsPollingInterval < c.minFeatureFlagsPollingInterval {
		c.Logger.Warnf("[FEATURE FLAGS] DefaultFeatureFlagsPollingInterval %s is below the minimum, raised to %s",
			c.DefaultFeatureFlagsPollingInterval, c.minFeatureFlagsPollingInterval)
		c.DefaultFeatureFlagsPollingInterval = c.minFeatureFlagsPollingInterval
	}

	if c.BatchSize == 0 {
		c.BatchSize = DefaultBatchSize
	}

	if c.MaxQueueSize == 0 {
		c.MaxQueueSize = DefaultMaxQueueSize
	}
	// The queue must be able to hold at least one full batch, otherwise a batch
	// could never accumulate before the queue overflows.
	if c.MaxQueueSize < c.BatchSize {
		c.MaxQueueSize = c.BatchSize
	}

	if c.CaptureAIBatchUploadTimeout == 0 {
		c.CaptureAIBatchUploadTimeout = DefaultCaptureAIBatchUploadTimeout
	}

	if c.CaptureAIMaxQueueSize <= 0 {
		c.CaptureAIMaxQueueSize = DefaultCaptureAIMaxQueueSize
	}

	if c.MaxBatchBytes <= 0 {
		c.MaxBatchBytes = DefaultMaxBatchBytes
	}

	if c.MaxRetryBackoff <= 0 {
		c.MaxRetryBackoff = DefaultMaxRetryBackoff
	}

	if c.RetryAfter == nil {
		c.RetryAfter = NewBackoff(defaultBackoffBase, defaultBackoffFactor, defaultBackoffJitter, c.MaxRetryBackoff).Duration
	}

	if c.now == nil {
		c.now = time.Now
	}

	if c.MaxRetries != nil && 0 <= *c.MaxRetries && *c.MaxRetries <= 9 {
		c.maxAttempts = 1 + *c.MaxRetries
	} else {
		c.maxAttempts = DefaultMaxAttempts
	}

	// Note: ShutdownTimeout == 0 means wait indefinitely (backward compatible).
	// Users opt-in to timeout by setting a positive duration.

	if c.BatchUploadTimeout == 0 {
		c.BatchUploadTimeout = DefaultBatchUploadTimeout
	}

	if c.BatchSubmitTimeout == 0 {
		c.BatchSubmitTimeout = DefaultBatchSubmitTimeout
	}

	if c.MaxEnqueuedRequests == 0 {
		c.MaxEnqueuedRequests = DefaultMaxEnqueuedRequests
	}

	if c.EmailRequestTimeout == 0 {
		c.EmailRequestTimeout = DefaultEmailRequestTimeout
	}

	if c.EmailRequestMaxRetries == nil {
		c.EmailRequestMaxRetries = Ptr(DefaultEmailRequestMaxRetries)
	}

	return c
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T {
	return &v
}
