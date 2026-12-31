package posthog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"
	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	unimplementedError = "not implemented"
	// CACHE_DEFAULT_SIZE is the number of feature flag calls tracked for local deduplication.
	CACHE_DEFAULT_SIZE = 300_000

	propertyGeoipDisable = "$geoip_disable"
	propertyIsServer     = "$is_server"
	propertyLib          = "$lib"
	propertyLibVersion   = "$lib_version"

	// DefaultIdleConns is the default max idle connections for the HTTP client.
	DefaultIdleConns = 100
	// DefaultIdleConnsPerHost is the default max idle connections per host.
	// This is higher than http.DefaultTransport's value of 2 to reduce
	// connection churn when sending batches.
	DefaultIdleConnsPerHost = 10
)

// EnqueueClient is the minimal interface implemented by clients that can queue PostHog messages.
type EnqueueClient interface {
	// Enqueue queues a message to be sent by the client when the conditions for a batch
	// upload are met. This is the main method you'll use:
	//
	//	client, err := posthog.NewWithConfig(apiKey, posthog.Config{
	//		Endpoint: "https://us.i.posthog.com",
	//	})
	//	if err != nil {
	//		return err
	//	}
	//	defer client.Close()
	//	_ = client.Enqueue(posthog.Capture{DistinctId: "user_123", Event: "signed_up"})
	//
	// Enqueue returns an error if the message couldn't be queued: ErrClosed when closed,
	// FieldError when required fields are blank, ErrSDKDisabled when disabled, or
	// ErrQueueFull when the in-memory queue is full. A full-queue drop returns ErrQueueFull
	// without blocking and isn't reported through Callback.Failure.
	//
	// Bulk or backfill workloads that can enqueue faster than the client uploads
	// should check the returned error for ErrQueueFull and throttle or retry (or
	// raise Config.MaxQueueSize), otherwise events are dropped rather than delayed.
	// Enqueue never reroutes $ai_ events to the AI lane; use Client.EnqueueAI instead.
	Enqueue(Message) error
}

// Client interface is the main API exposed by the posthog package.
// Values that satisfy this interface are returned by the client constructors
// provided by the package and provide a way to send messages via the HTTP API.
type Client interface {
	EnqueueClient

	// EnqueueAI queues a message for PostHog's dedicated AI capture endpoint
	// instead of the analytics one. Use it for LLM observability events
	// ($ai_generation, $ai_span, $ai_trace and the rest).
	//
	// The two lanes are independent: the AI lane has its own queue, worker and
	// retry state, so a multi-megabyte AI event cannot delay analytics events,
	// and it is started on first use so clients that never call this pay
	// nothing for it.
	//
	// EnqueueAI performs no routing check of its own. The server decides
	// whether an event belongs on this lane and reports the verdict per event,
	// so a misrouted event comes back as a terminal drop through
	// Callback.Failure rather than being rejected locally. Enqueue likewise
	// never reroutes AI-named events to this lane.
	//
	// It returns the same errors as Enqueue.
	EnqueueAI(Message) error

	// Flush sends queued messages and waits for the current delivery cycle without
	// closing the client. It covers the AI lane once EnqueueAI has started it,
	// and never starts that lane itself. Retryable failures end the cycle while
	// the transport retains the events for its scheduled retry. Flush does not
	// bypass retry backoff. Delivery failures use the existing retry policy and
	// Callback.Failure; a nil result does not guarantee successful ingestion.
	// Use FlushWithContext to bound the wait. Do not call a blocking Flush from
	// a delivery callback, which is itself part of the delivery cycle.
	Flush() error

	// FlushWithContext is Flush with a caller-controlled deadline. Cancellation
	// stops only this caller's wait, not delivery or future use of the client.
	// Messages accepted before the call are covered; concurrent Enqueue calls may
	// be included in this cycle or a later one. Calls after Close return ErrClosed.
	FlushWithContext(context.Context) error

	// Close shuts down the client, drains pending analytics and AI batches, stops
	// feature flag polling (calling FlagDefinitionCacheProvider.Shutdown when set),
	// and waits for in-flight Emails requests under one shared deadline.
	//
	// If Config.ShutdownTimeout is positive, Close uses it as the deadline, returning
	// a wrapped context error if it expires. Otherwise it waits indefinitely.
	// Repeated Close calls and later Enqueue, EnqueueAI, Flush, FlushWithContext,
	// and configured flag reload calls return ErrClosed, and later Emails requests
	// fail with client_closed.
	Close() error

	// IsFeatureEnabled evaluates one feature flag for a user and returns the same
	// value as GetFeatureFlag: a variant string for multivariate flags or a bool
	// for boolean flags. The FeatureFlagPayload parameter supplies the flag key,
	// distinct ID, optional groups/properties, and evaluation options.
	// Deprecated: Prefer EvaluateFlags for new code.
	IsFeatureEnabled(FeatureFlagPayload) (interface{}, error)

	// GetFeatureFlag evaluates one feature flag for a user. It returns a variant
	// string for multivariate flags, true or false for boolean flags, false with
	// nil error when the flag is missing/disabled, and an error for evaluation failures.
	// Deprecated: Prefer EvaluateFlags for new code.
	GetFeatureFlag(FeatureFlagPayload) (interface{}, error)

	// GetFeatureFlagResult evaluates one feature flag and returns its value and payload together.
	// Use this instead of calling GetFeatureFlag and GetFeatureFlagPayload separately.
	// An existing flag that evaluates to false returns &FeatureFlagResult{Enabled: false}
	// with a nil error. It returns ErrFlagNotFound when the flag doesn't exist or is omitted
	// from the response, ErrNoSecretKey when OnlyEvaluateLocally is true without SecretKey,
	// WorkloadIdentity, or a FlagDefinitionCacheProvider, and the underlying evaluation
	// error when definition loading, local matching, or the remote /flags request fails.
	GetFeatureFlagResult(FeatureFlagPayload) (*FeatureFlagResult, error)

	// GetFeatureFlagPayload returns the payload for the matching flag value, or an
	// empty string when no payload is configured, the configured payload is not
	// valid JSON, or the flag is missing/disabled.
	// Deprecated: Use GetFeatureFlagResult instead, which returns both the flag value
	// and payload while properly tracking feature flag usage.
	GetFeatureFlagPayload(FeatureFlagPayload) (string, error)

	// GetRemoteConfigPayload returns the decrypted payload for a remote config flag key.
	// It requires Config.SecretKey and returns ErrNoSecretKey when missing.
	//
	// Requests go to Config.AppHost when set (otherwise Config.Endpoint) and use
	// Config.BatchUploadTimeout rather than Config.FeatureFlagRequestTimeout.
	// Non-200 HTTP responses and unreadable JSON bodies return an error.
	GetRemoteConfigPayload(string) (string, error)

	// GetAllFlags evaluates all flags for a user. Returned values are booleans for
	// boolean flags and strings for multivariate variants. It returns ErrNoSecretKey
	// when OnlyEvaluateLocally is true without SecretKey, WorkloadIdentity, or a
	// FlagDefinitionCacheProvider.
	GetAllFlags(FeatureFlagPayloadNoKey) (map[string]interface{}, error)

	// EvaluateFlags returns a snapshot of feature-flag evaluations for the
	// given distinct_id using at most one /flags request. Returns ErrNoDistinctID
	// if DistinctId is empty. Pass the returned snapshot to a Capture event via
	// Capture.Flags (or flags.OnlyAccessed() / flags.Only(...)) to attach
	// $feature/<key> and $active_feature_flags properties without another network call.
	// Calls to IsEnabled and GetFlag on the snapshot fire deduped
	// $feature_flag_called events, while GetFlagPayload doesn't.
	//
	//	flags, err := client.EvaluateFlags(posthog.EvaluateFlagsPayload{
	//		DistinctId: "user_123",
	//	})
	//	if err == nil && flags.IsEnabled("new-checkout") {
	//		payload := flags.GetFlagPayload("new-checkout")
	//		_ = payload
	//	}
	//	_ = client.Enqueue(posthog.Capture{
	//		DistinctId: "user_123",
	//		Event:      "checkout_started",
	//		Flags:      flags.OnlyAccessed(),
	//	})
	//
	// If FlagKeys contains a key missing from loaded local definitions,
	// EvaluateFlags includes it in the remote /flags fallback unless
	// OnlyEvaluateLocally is true. If the remote request fails after some flags
	// were resolved locally, EvaluateFlags returns a non-nil snapshot containing
	// the locally-evaluated flags alongside the error so the caller can still
	// branch on what was resolved.
	// If OnlyEvaluateLocally is true and none of SecretKey, WorkloadIdentity, or a
	// FlagDefinitionCacheProvider is configured, returns ErrNoSecretKey.
	EvaluateFlags(EvaluateFlagsPayload) (*FeatureFlagEvaluations, error)

	// ReloadFeatureFlags schedules an asynchronous reload of local feature flag
	// definitions and returns immediately without waiting for the fetch.
	// If none of SecretKey, WorkloadIdentity, or a FlagDefinitionCacheProvider is
	// configured, returns ErrNoSecretKey. Returns ErrClosed after Close when flags are
	// configured.
	//
	// To wait for the reload and inspect fetch errors such as
	// ErrFlagDefinitionsQuotaLimited, assert Client to FlagReloader and call
	// ReloadFeatureFlagsWithContext.
	ReloadFeatureFlags() error

	// CloseWithContext shuts down the client under ctx's deadline, draining pending
	// analytics and AI batches, stopping feature flag polling (calling
	// FlagDefinitionCacheProvider.Shutdown when set), and waiting for in-flight
	// Emails requests under one shared deadline.
	//
	// If ctx expires before shutdown completes, in-flight requests are aborted and
	// CloseWithContext returns a wrapped context error. Repeated calls return ErrClosed.
	CloseWithContext(context.Context) error

	// Emails sends transactional email from PostHog email templates or from
	// content your code rendered, and reads the status of each email it sent.
	// It needs Config.SecretKey, a project secret API key with the
	// transactional_email:write scope. Close waits for email requests in flight, and a
	// request after Close fails with the code client_closed.
	Emails() Emails
}

// preparedMessage bundles a pre-serialized message with the original APIMessage.
// The data field contains pre-serialized JSON for efficient batch building.
// The msg field retains the original APIMessage for callbacks.
// Size is obtained via len(data) - O(1) since json.RawMessage is []byte.
// messageEventName names a message in log lines, which carry the event name but
// never its content.
func messageEventName(msg APIMessage) string {
	if m, ok := msg.(CaptureInApi); ok {
		return m.Event
	}
	return fmt.Sprintf("%T", msg)
}

type preparedMessage struct {
	data json.RawMessage // pre-serialized JSON for batch submission
	msg  APIMessage      // original message for callbacks
	// uuid is the per-event UUID, used to correlate per-event results in the
	// capture response.
	uuid string
	// removal is set when the event's AI content was removed to fit the limit.
	removal *contentRemoval
}

// preparedBatch holds both raw data for efficient serialization and
// original API messages for callbacks.
type preparedBatch struct {
	done *delivery
	data []json.RawMessage // pre-serialized messages for batch submission
	msgs []APIMessage      // original messages for callbacks
	// uuids holds the per-event UUID aligned with data/msgs, used by the send
	// path to correlate per-event results.
	uuids []string
	// removals is aligned with data, nil for an event sent with its content.
	removals []*contentRemoval
}

func (b *preparedBatch) add(p preparedMessage) {
	b.data = append(b.data, p.data)
	b.msgs = append(b.msgs, p.msg)
	b.uuids = append(b.uuids, p.uuid)
	b.removals = append(b.removals, p.removal)
}

func (b preparedBatch) message(i int) preparedMessage {
	return preparedMessage{data: b.data[i], msg: b.msgs[i], uuid: b.uuids[i], removal: b.removals[i]}
}

type client struct {
	Config
	key string

	// analytics is the capture pipeline every event flows through unless the
	// caller chose another lane explicitly.
	analytics *lane

	// ai is the capture-ai pipeline, started on the first EnqueueAI so clients
	// that never send AI events pay for no extra goroutine or queue.
	ai     atomic.Pointer[lane]
	aiOnce sync.Once

	// quit is closed to signal every lane's loop to stop and drain. Each lane
	// closes its own shutdown channel once it has finished.
	quit chan struct{}

	// Context and cancel function for graceful shutdown.
	// When Close is called, the context is cancelled to signal all goroutines
	// to stop, including in-flight HTTP requests.
	ctx    context.Context
	cancel context.CancelFunc

	// closeOnce ensures Close is idempotent
	closeOnce sync.Once

	// closed is set to true when the client is closed, used to fast-fail Enqueue
	closed atomic.Bool

	// disabled is set by Disable or Config.Disabled and cleared by Enable.
	// disableMu keeps it in step with the flag poller's paused state.
	disabled  atomic.Bool
	disableMu sync.Mutex

	// sendMu orders queue sends against shutdown. Senders hold it for read
	// while handing a message to a lane; Close takes it for write to set
	// closed, so no send can be in flight when a loop closes its queue.
	sendMu sync.RWMutex

	// This HTTP client is used to send requests to the backend, it uses the
	// HTTP transport provided in the configuration.
	http http.Client

	// secretKeyHTTP sends the requests that carry the secret key. See
	// secretKeyHTTPClient.
	secretKeyHTTP http.Client

	// A background poller for fetching feature flags
	featureFlagsPoller *FeatureFlagsPoller

	distinctIdsFeatureFlagsReported *lru.Cache[flagUser, struct{}]

	// Decider for feature flag methods
	decider decider

	emails *emailSender
}

type flagUser struct {
	distinctID string
	flagKey    string
	flagValue  string
	deviceID   string
	// canonical JSON of the groups map (keys sorted) — empty when no groups
	// were passed. Lets the same `(user, flag, value)` fire a separate
	// `$feature_flag_called` event for each distinct group context, so
	// group-scoped flags don't undercount exposures when a user is evaluated
	// under multiple groups in the same process.
	groupsRepr string
}

// personalAPIKeyPrefix marks a personal API key, which capture always rejects
// as a project API key.
const personalAPIKeyPrefix = "phx_"

// New creates a Client with the default Config (Endpoint: https://us.i.posthog.com)
// and the provided PostHog project API key (phc_...).
//
//	client, err := posthog.New("<ph_project_api_key>")
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//
// The apiKey parameter is trimmed before use. A missing or personal (phx_...)
// API key gives a disabled client with a nil error, as described on NewWithConfig.
func New(apiKey string) (Client, error) {
	return NewWithConfig(apiKey, Config{})
}

// NewWithConfig creates a Client with the provided PostHog project API key (phc_...)
// and Config. Keep one client for your server's lifetime and call Close on exit.
//
//	client, err := posthog.NewWithConfig("<ph_project_api_key>", posthog.Config{
//		Endpoint:  "https://us.i.posthog.com",
//		SecretKey: "phs_...", // optional, for local flag evaluation, remote config, and emails
//	})
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//
// The apiKey, Config.Endpoint, Config.SecretKey, and Config.PersonalApiKey values are trimmed before use.
// It returns a ConfigError when config contains invalid values such as negative
// intervals or out-of-range retry settings, with a nil Client.
//
// A disabled client sends nothing. Its methods return default values and
// ErrSDKDisabled, and its Emails methods fail with client_disabled.
// NewWithConfig returns one with a nil error when Config.Disabled is set, or
// when apiKey is empty or a personal API key (phx_...). The last two log an
// error so a missing key never stops the app, and stay disabled. A client built
// with Config.Disabled and a valid apiKey can be enabled with Disabler.Enable.
func NewWithConfig(apiKey string, config Config) (cli Client, err error) {
	if err = config.Validate(); err != nil {
		return
	}

	config = makeConfig(config)
	apiKey = strings.TrimSpace(apiKey)
	if len(apiKey) == 0 {
		config.Logger.Errorf("posthog apiKey is empty after trimming whitespace; %s", ErrSDKDisabled)
		return newNoopClient(config), nil
	}
	if strings.HasPrefix(apiKey, personalAPIKeyPrefix) {
		config.Logger.Errorf("posthog apiKey is a personal API key (%s...), not a project API key; %s", personalAPIKeyPrefix, ErrSDKDisabled)
		return newNoopClient(config), nil
	}
	reportedCache, err := lru.New[flagUser, struct{}](CACHE_DEFAULT_SIZE)
	if err != nil && config.Logger != nil {
		config.Logger.Errorf("Error creating cache for reported flags: %v", err)
	}

	// Queue sizing: each lane's message queue is sized by its own
	// maxQueueSize; the batch queue by MaxEnqueuedRequests (default 1000).
	// Defaults and the MaxQueueSize >= BatchSize clamp are applied in makeConfig.
	ctx, cancel := context.WithCancel(context.Background())
	// One Transport, shared by both lanes and the flags client, so they share
	// the connection pool while each lane keeps its own upload timeout.
	httpClient := makeHttpClient(config.Transport, config.BatchUploadTimeout)
	c := &client{
		Config:                          config,
		key:                             apiKey,
		analytics:                       newLane(analyticsLaneConfig(config), config.MaxEnqueuedRequests, httpClient.Transport),
		quit:                            make(chan struct{}),
		ctx:                             ctx,
		cancel:                          cancel,
		http:                            httpClient,
		distinctIdsFeatureFlagsReported: reportedCache,
	}
	c.secretKeyHTTP = secretKeyHTTPClient(config, c.http)
	c.emails = newEmailSender(config, c.http.Transport)
	c.emails.clientDisabled = &c.disabled
	c.disabled.Store(config.Disabled)

	c.decider, err = newFlagsClient(apiKey, config.Endpoint, c.http, config.FeatureFlagRequestTimeout, c.Logger, config.FeatureFlagRequestMaxRetries)
	if err != nil {
		return nil, fmt.Errorf("error creating flags client: %v", err)
	}

	secretKey := c.Config.effectiveSecretKey()
	if len(secretKey) > 0 || c.FlagDefinitionCacheProvider != nil || c.WorkloadIdentity != nil {
		c.featureFlagsPoller, err = newStoppedFeatureFlagsPoller(
			c.key,
			secretKey,
			c.Logger,
			c.Config.secretKeyHost(),
			c.secretKeyHTTP,
			c.Config.featureFlagsPollTick(),
			c.FeatureFlagRequestTimeout,
			c.decider,
			c.Config.GetDisableGeoIP(),
			c.FlagDefinitionCacheProvider,
		)
		if err != nil {
			return nil, err
		}
		c.featureFlagsPoller.now = c.now
		if c.DisableFeatureFlagsPolling {
			c.Logger.Warnf("[FEATURE FLAGS] Automatic flag definition polling is disabled (DisableFeatureFlagsPolling); definitions refresh only through ReloadFeatureFlags or ReloadFeatureFlagsWithContext")
		}
		if c.WorkloadIdentity != nil {
			c.featureFlagsPoller.workloadTokens = newWorkloadTokenSource(c.Config, c.secretKeyHTTP)
		}
		if config.Disabled {
			c.featureFlagsPoller.setPaused(true)
		} else {
			c.featureFlagsPoller.start()
		}
	}

	go c.loop(c.analytics)

	cli = c
	return
}

func makeHttpClient(transport http.RoundTripper, timeout time.Duration) http.Client {
	// If no custom transport provided, clone DefaultTransport with tuned connection pool
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.MaxIdleConns = DefaultIdleConns
		t.MaxIdleConnsPerHost = DefaultIdleConnsPerHost
		transport = t
	}

	return http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func cloneMessageProperties(properties Properties) Properties {
	if properties == nil {
		return nil
	}
	clone := make(Properties, len(properties))
	for key, value := range properties {
		clone[key] = cloneMessagePropertyValue(value)
	}
	return clone
}

func cloneMessageGroups(groups Groups) Groups {
	if groups == nil {
		return nil
	}
	clone := make(Groups, len(groups))
	for key, value := range groups {
		clone[key] = value
	}
	return clone
}

func cloneMessageOptions(options Options) Options {
	if options == nil {
		return nil
	}
	clone := make(Options, len(options))
	for key, value := range options {
		clone[key] = cloneMessagePropertyValue(value)
	}
	return clone
}

// hookOptions clones options for a BeforeSend hook, and returns an empty map
// for nil so a hook can call Set without checking.
func hookOptions(options Options) Options {
	if options == nil {
		return NewOptions()
	}
	return cloneMessageOptions(options)
}

func cloneMessagePropertyValue(value interface{}) interface{} {
	// A nil map or slice must stay nil: it serializes as null, which an empty
	// copy would turn into {} or []. The typed-slice copies below use
	// append(v[:0:0], ...) so an empty slice also stays [] rather than null.
	if isNilValue(value) {
		return value
	}
	switch v := value.(type) {
	case Properties:
		return cloneMessageProperties(v)
	case Groups:
		return cloneMessageGroups(v)
	case Options:
		return cloneMessageOptions(v)
	case map[string]interface{}:
		clone := make(map[string]interface{}, len(v))
		for key, nested := range v {
			clone[key] = cloneMessagePropertyValue(nested)
		}
		return clone
	case map[string]string:
		clone := make(map[string]string, len(v))
		for key, nested := range v {
			clone[key] = nested
		}
		return clone
	case map[string]bool:
		clone := make(map[string]bool, len(v))
		for key, nested := range v {
			clone[key] = nested
		}
		return clone
	case map[string]int:
		clone := make(map[string]int, len(v))
		for key, nested := range v {
			clone[key] = nested
		}
		return clone
	case map[string]int64:
		clone := make(map[string]int64, len(v))
		for key, nested := range v {
			clone[key] = nested
		}
		return clone
	case map[string]float64:
		clone := make(map[string]float64, len(v))
		for key, nested := range v {
			clone[key] = nested
		}
		return clone
	case []interface{}:
		clone := make([]interface{}, len(v))
		for i, nested := range v {
			clone[i] = cloneMessagePropertyValue(nested)
		}
		return clone
	case []string:
		return append(v[:0:0], v...)
	case []bool:
		return append(v[:0:0], v...)
	case []int:
		return append(v[:0:0], v...)
	case []int64:
		return append(v[:0:0], v...)
	case []float64:
		return append(v[:0:0], v...)
	}
	return value
}

func cloneExceptionFingerprint(fingerprint *string) *string {
	if fingerprint == nil {
		return nil
	}
	clone := *fingerprint
	return &clone
}

func cloneExceptionList(items []ExceptionItem) []ExceptionItem {
	if items == nil {
		return nil
	}
	clone := make([]ExceptionItem, len(items))
	for i, item := range items {
		if item.Mechanism != nil {
			mechanism := *item.Mechanism
			if item.Mechanism.Handled != nil {
				handled := *item.Mechanism.Handled
				mechanism.Handled = &handled
			}
			if item.Mechanism.Synthetic != nil {
				synthetic := *item.Mechanism.Synthetic
				mechanism.Synthetic = &synthetic
			}
			if item.Mechanism.ExceptionId != nil {
				exceptionID := *item.Mechanism.ExceptionId
				mechanism.ExceptionId = &exceptionID
			}
			if item.Mechanism.ParentId != nil {
				parentID := *item.Mechanism.ParentId
				mechanism.ParentId = &parentID
			}
			item.Mechanism = &mechanism
		}
		if item.Stacktrace != nil {
			stacktrace := *item.Stacktrace
			if item.Stacktrace.Frames != nil {
				stacktrace.Frames = append([]StackFrame(nil), item.Stacktrace.Frames...)
			}
			item.Stacktrace = &stacktrace
		}
		clone[i] = item
	}
	return clone
}

func isolateBeforeSendMessage(msg Message) Message {
	switch m := msg.(type) {
	case Alias:
		m.EventProperties = cloneMessageProperties(m.EventProperties)
		m.Options = hookOptions(m.Options)
		return m
	case Identify:
		m.Properties = cloneMessageProperties(m.Properties)
		m.EventProperties = cloneMessageProperties(m.EventProperties)
		m.Options = hookOptions(m.Options)
		return m
	case GroupIdentify:
		m.Properties = cloneMessageProperties(m.Properties)
		m.EventProperties = cloneMessageProperties(m.EventProperties)
		m.Options = hookOptions(m.Options)
		return m
	case Capture:
		m.Properties = cloneMessageProperties(m.Properties)
		m.Groups = cloneMessageGroups(m.Groups)
		m.Options = hookOptions(m.Options)
		m.SendFeatureFlags = nil
		m.Flags = nil
		return m
	case Exception:
		m.Properties = cloneMessageProperties(m.Properties)
		m.Options = hookOptions(m.Options)
		m.ExceptionList = cloneExceptionList(m.ExceptionList)
		m.ExceptionFingerprint = cloneExceptionFingerprint(m.ExceptionFingerprint)
		// DebugImage is a flat value struct, so copying the slice is a deep clone.
		if m.DebugImages != nil {
			m.DebugImages = append([]DebugImage(nil), m.DebugImages...)
		}
		return m
	}
	return msg
}

func dereferenceMessage(msg Message) Message {
	switch m := msg.(type) {
	case *Alias:
		if m == nil {
			return nil
		}
		return *m
	case *Identify:
		if m == nil {
			return nil
		}
		return *m
	case *GroupIdentify:
		if m == nil {
			return nil
		}
		return *m
	case *Capture:
		if m == nil {
			return nil
		}
		return *m
	case *Exception:
		if m == nil {
			return nil
		}
		return *m
	}

	return msg
}

func (c *client) processBeforeSend(msg Message) (Message, bool) {
	msg = withoutShadowedLegacyPersonProfile(msg)
	if c.BeforeSend == nil {
		return msg, true
	}

	messageType := fmt.Sprintf("%T", msg)
	next, ok := c.runBeforeSendHook(c.BeforeSend, isolateBeforeSendMessage(msg))
	if !ok {
		return nil, false
	}
	if next == nil {
		c.Warnf("BeforeSend returned nil for %s; dropping message", messageType)
		return nil, false
	}

	next = dereferenceMessage(next)
	if next == nil {
		c.Warnf("BeforeSend returned nil for %s; dropping message", messageType)
		return nil, false
	}
	if nextType := fmt.Sprintf("%T", next); nextType != messageType {
		c.Errorf("BeforeSend returned %s instead of %s; dropping message", nextType, messageType)
		return nil, false
	}
	if err := next.Validate(); err != nil {
		c.Errorf("BeforeSend returned invalid %s: %v; dropping message", messageType, err)
		return nil, false
	}
	return next, true
}

func (c *client) runBeforeSendHook(hook BeforeSendFunc, msg Message) (next Message, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			// Log the panic's type, never its value: the value can hold the
			// event data the hook was removing.
			c.Errorf("panic in BeforeSend hook for event %q (%T); dropping message", msg.apifyEvent().event, r)
			next = nil
			ok = false
		}
	}()
	return hook(msg), true
}

func (c *client) Enqueue(msg Message) error {
	return c.EnqueueWithContext(context.Background(), msg)
}

func (c *client) EnqueueWithContext(ctx context.Context, msg Message) error {
	return c.enqueueTo(ctx, msg, c.analytics)
}

// EnqueueAI queues a message for the dedicated AI capture endpoint. See the
// EnqueueAI method on Client for the contract.
func (c *client) EnqueueAI(msg Message) error {
	return c.EnqueueAIWithContext(context.Background(), msg)
}

// EnqueueAIWithContext is EnqueueAI with a RequestContext-carrying context.
func (c *client) EnqueueAIWithContext(ctx context.Context, msg Message) error {
	if c.disabled.Load() && !c.closed.Load() {
		return ErrSDKDisabled
	}
	l := c.aiLane()
	if l == nil {
		return ErrClosed
	}
	return c.enqueueTo(ctx, msg, l)
}

// enqueueTo validates and enriches msg, then hands it to one lane's queue. The
// enrichment is identical for every lane; only the destination differs.
func (c *client) enqueueTo(ctx context.Context, msg Message, l *lane) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Fast path: check if client is closed before doing any work
	if c.closed.Load() {
		return ErrClosed
	}
	if c.disabled.Load() {
		return ErrSDKDisabled
	}

	msg = dereferenceMessage(msg)
	msg = withIdentifyStylePersonProfile(ctx, msg)

	var ts = c.now()

	// Helper to send prepared message with panic recovery. Non-blocking: if the
	// `msgs` queue is full, the new message is dropped and ErrQueueFull is returned
	// rather than blocking the caller, matching the posthog-python and posthog-rs
	// SDKs. The drop is reported only via the returned error -- no callback or log
	// is invoked on the caller's goroutine, so a sustained overload stays cheap.
	sendPrepared := func(prepared preparedMessage) {
		// Held for read across the send so Close cannot mark the client closed --
		// and a lane's loop cannot then close its queue -- while this send runs.
		// Sending on a closed channel is a data race, not merely a panic to recover.
		c.sendMu.RLock()
		defer c.sendMu.RUnlock()
		if c.closed.Load() {
			err = ErrClosed
			return
		}
		select {
		case l.msgs <- prepared:
		default:
			err = ErrQueueFull
		}
	}

	switch m := msg.(type) {
	case Alias:
		m.DistinctId, m.Alias = blankAsMissing(m.DistinctId), blankAsMissing(m.Alias)
		if err = m.Validate(); err != nil {
			return
		}
		m.Type = "alias"
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.Timestamp = makeTimestamp(m.Timestamp, ts)
		m.DisableGeoIP = c.GetDisableGeoIP()
		m.IsServer = c.GetIsServer()
		ctxProperties, ctxOptions := requestContextLayers(ctx, true)
		m.EventProperties = fillSDKProperties(fillProperties(m.EventProperties, ctxProperties, c.DefaultEventProperties), m.IsServer, m.DisableGeoIP)
		m.Options = fillOptions(m.Options, ctxOptions, c.DefaultEventOptions)
		processed, shouldSend := c.processBeforeSend(m)
		if !shouldSend {
			return nil
		}
		m = processed.(Alias)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.IsServer = boolProperty(m.EventProperties, propertyIsServer)
		m.DisableGeoIP = boolProperty(m.EventProperties, propertyGeoipDisable)
		data, apiMsg, eventUuid, serErr := prepareForSend(m, c.Logger)
		if serErr != nil {
			c.notifyLocalFailure(l, []APIMessage{apiMsg}, serErr)
			return
		}
		sendPrepared(preparedMessage{data: data, msg: apiMsg, uuid: eventUuid})
		return

	case Identify:
		m.DistinctId = blankAsMissing(m.DistinctId)
		if err = m.Validate(); err != nil {
			return
		}
		m.Type = "identify"
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.Timestamp = makeTimestamp(m.Timestamp, ts)
		m.DisableGeoIP = c.GetDisableGeoIP()
		m.IsServer = c.GetIsServer()
		ctxProperties, ctxOptions := requestContextLayers(ctx, true)
		m.EventProperties = fillSDKProperties(fillProperties(m.EventProperties, ctxProperties, c.DefaultEventProperties), m.IsServer, m.DisableGeoIP)
		m.Options = fillOptions(m.Options, ctxOptions, c.DefaultEventOptions)
		processed, shouldSend := c.processBeforeSend(m)
		if !shouldSend {
			return nil
		}
		m = processed.(Identify)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.IsServer = boolProperty(m.EventProperties, propertyIsServer)
		m.DisableGeoIP = boolProperty(m.EventProperties, propertyGeoipDisable)
		data, apiMsg, eventUuid, serErr := prepareForSend(m, c.Logger)
		if serErr != nil {
			c.notifyLocalFailure(l, []APIMessage{apiMsg}, serErr)
			return
		}
		sendPrepared(preparedMessage{data: data, msg: apiMsg, uuid: eventUuid})
		return

	case GroupIdentify:
		if err = m.Validate(); err != nil {
			return
		}
		m.DistinctId = groupIdentifyDistinctID(ctx, m)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.Timestamp = makeTimestamp(m.Timestamp, ts)
		m.DisableGeoIP = c.GetDisableGeoIP()
		m.IsServer = c.GetIsServer()
		ctxProperties, ctxOptions := requestContextLayers(ctx, false)
		m.EventProperties = fillSDKProperties(fillProperties(m.EventProperties, ctxProperties, c.DefaultEventProperties), m.IsServer, m.DisableGeoIP)
		m.Options = fillOptions(m.Options, ctxOptions, c.DefaultEventOptions)
		processed, shouldSend := c.processBeforeSend(m)
		if !shouldSend {
			return nil
		}
		m = processed.(GroupIdentify)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.IsServer = boolProperty(m.EventProperties, propertyIsServer)
		m.DisableGeoIP = boolProperty(m.EventProperties, propertyGeoipDisable)
		data, apiMsg, eventUuid, serErr := prepareForSend(m, c.Logger)
		if serErr != nil {
			c.notifyLocalFailure(l, []APIMessage{apiMsg}, serErr)
			return
		}
		sendPrepared(preparedMessage{data: data, msg: apiMsg, uuid: eventUuid})
		return

	case Capture:
		if err = validateCaptureEvent(m); err != nil {
			return
		}
		m.Type = "capture"
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.Timestamp = makeTimestamp(m.Timestamp, ts)
		m.IsServer = c.GetIsServer()
		captureContext, captureContextErr := resolveCaptureContext(ctx, m.DistinctId, "posthog.Capture")
		if captureContextErr != nil {
			err = captureContextErr
			return
		}
		m.DistinctId = captureContext.distinctID
		// Enrichment below writes into Properties, so copy the caller's map.
		m.Properties = captureContext.withSessionID(make(Properties, len(m.Properties)).Merge(m.Properties))
		if err = m.Validate(); err != nil {
			return
		}
		// Fill context and defaults before flag enrichment so they beat SDK-generated flag properties.
		m.Properties, m.Options = captureContext.fillEvent(m.Properties, m.Options, c.DefaultEventProperties, c.DefaultEventOptions)
		if m.Flags != nil {
			if m.shouldSendFeatureFlags() {
				c.Warnf("[FEATURE FLAGS] Both Flags and SendFeatureFlags were set on Capture; using Flags and ignoring SendFeatureFlags.")
			}
			// Generated flag properties go down first so user-supplied
			// Properties override them on conflict — matches the Python SDK's
			// merge order so callers can manually overwrite $feature/<key>
			// or $active_feature_flags if they need to.
			m.Properties = m.Flags.eventProperties().Merge(m.Properties)
		} else if m.shouldSendFeatureFlags() && !captureContext.generatedPersonlessDistinctID {
			// Add all feature variants to event. Skip for generated personless IDs so
			// feature flag evaluation always uses a stable caller- or context-supplied ID.
			personProperties := NewProperties()
			groupProperties := map[string]Properties{}
			opts := m.getFeatureFlagsOptions()

			// Use custom properties if provided via options
			if opts != nil {
				if opts.PersonProperties != nil {
					personProperties = opts.PersonProperties
				}
				if opts.GroupProperties != nil {
					groupProperties = opts.GroupProperties
				}
			}

			featureVariants, err := c.getFeatureVariantsWithOptions(m.DistinctId, m.Groups, personProperties, groupProperties, opts)
			if err != nil {
				c.Errorf("unable to get feature variants - %s", err)
			}

			if m.Properties == nil {
				m.Properties = NewProperties()
			}

			// Like the Flags snapshot path, a value the caller set wins.
			activeFeatureFlags := make([]string, 0, len(featureVariants))
			for feature, variant := range featureVariants {
				propKey := fmt.Sprintf("$feature/%s", feature)
				if _, set := m.Properties[propKey]; !set {
					m.Properties[propKey] = variant
				}
				// $active_feature_flags lists only flags that resolved to a non-false value.
				if variant != false {
					activeFeatureFlags = append(activeFeatureFlags, feature)
				}
			}
			// Sort for deterministic output, matching the snapshot Flags.eventProperties() path.
			sort.Strings(activeFeatureFlags)
			if _, set := m.Properties["$active_feature_flags"]; !set {
				m.Properties["$active_feature_flags"] = activeFeatureFlags
			}
		}
		m.Properties = fillSDKProperties(m.Properties, m.IsServer, c.GetDisableGeoIP())
		if m.minimalFlagCalledEvent {
			m.Properties = minimalFlagCalledEventProperties(m.Properties)
		}
		processed, shouldSend := c.processBeforeSend(m)
		if !shouldSend {
			return nil
		}
		m = processed.(Capture)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.IsServer = boolProperty(m.Properties, propertyIsServer)
		data, apiMsg, eventUuid, serErr := prepareForSend(m, c.Logger)
		if serErr != nil {
			c.notifyLocalFailure(l, []APIMessage{apiMsg}, serErr)
			return
		}
		sendPrepared(preparedMessage{data: data, msg: apiMsg, uuid: eventUuid})
		return

	case Exception:
		m.Type = "exception"
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.Timestamp = makeTimestamp(m.Timestamp, ts)
		m.DisableGeoIP = c.GetDisableGeoIP()
		m.IsServer = c.GetIsServer()
		captureContext, captureContextErr := resolveCaptureContext(ctx, m.DistinctId, "posthog.Exception")
		if captureContextErr != nil {
			err = captureContextErr
			return
		}
		m.DistinctId = captureContext.distinctID
		m.Properties = captureContext.withSessionID(m.Properties)
		if err = m.Validate(); err != nil {
			return
		}
		m.Properties, m.Options = captureContext.fillEvent(m.Properties, m.Options, c.DefaultEventProperties, c.DefaultEventOptions)
		m.Properties = fillSDKProperties(m.Properties, m.IsServer, m.DisableGeoIP)
		processed, shouldSend := c.processBeforeSend(m)
		if !shouldSend {
			return nil
		}
		m = processed.(Exception)
		m.Uuid = resolveEventUUID(m.Uuid, c.Logger)
		m.IsServer = boolProperty(m.Properties, propertyIsServer)
		m.DisableGeoIP = boolProperty(m.Properties, propertyGeoipDisable)
		data, apiMsg, eventUuid, serErr := prepareForSend(m, c.Logger)
		if serErr != nil {
			c.notifyLocalFailure(l, []APIMessage{apiMsg}, serErr)
			return
		}
		sendPrepared(preparedMessage{data: data, msg: apiMsg, uuid: eventUuid})
		return

	default:
		if err = msg.Validate(); err != nil {
			return
		}
		err = fmt.Errorf("messages with custom types cannot be enqueued: %T", msg)
		return
	}
}

func (c *client) IsFeatureEnabled(flagConfig FeatureFlagPayload) (interface{}, error) {
	if c.disabled.Load() {
		return false, ErrSDKDisabled
	}
	if err := flagConfig.validate(); err != nil {
		return false, err
	}

	result, err := c.GetFeatureFlag(flagConfig)
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (c *client) ReloadFeatureFlags() error {
	if c.disabled.Load() {
		return ErrSDKDisabled
	}
	if c.featureFlagsPoller == nil {
		c.warnPersonalAPIKeyMissing("ReloadFeatureFlags")
		return ErrNoSecretKey
	}
	if c.closed.Load() {
		return ErrClosed
	}
	c.featureFlagsPoller.ForceReload()
	if c.closed.Load() {
		return ErrClosed
	}
	return nil
}

// FlagReloader is implemented by clients that can reload local feature flag
// definitions and wait for the result. Assert a Client to it:
//
//	if r, ok := client.(posthog.FlagReloader); ok {
//		err := r.ReloadFeatureFlagsWithContext(ctx)
//	}
type FlagReloader interface {
	// ReloadFeatureFlagsWithContext fetches local feature flag definitions now
	// and returns once they are in use, or with the error that kept them from
	// loading. ReloadFeatureFlags only schedules the fetch.
	ReloadFeatureFlagsWithContext(ctx context.Context) error
}

var _ FlagReloader = (*client)(nil)

// ReloadFeatureFlagsWithContext fetches local feature flag definitions and waits
// until they are in use. It returns ctx.Err() if ctx ends first; the fetch then
// still completes in the background. It needs a SecretKey, WorkloadIdentity, or
// a FlagDefinitionCacheProvider, like ReloadFeatureFlags.
func (c *client) ReloadFeatureFlagsWithContext(ctx context.Context) error {
	if c.disabled.Load() {
		return ErrSDKDisabled
	}
	if c.featureFlagsPoller == nil {
		c.warnPersonalAPIKeyMissing("ReloadFeatureFlagsWithContext")
		return ErrNoSecretKey
	}
	if c.closed.Load() {
		return ErrClosed
	}
	return c.featureFlagsPoller.reloadAndWait(ctx)
}

func (c *client) GetFeatureFlagPayload(flagConfig FeatureFlagPayload) (string, error) {
	// Non-standard: This method historically left `SendFeatureFlagEvents` as nil.
	// Once `flagConfig.validate()` is called, it sets it to true by default.
	//
	// To preserve historical behavior, we do not coerce to false, deviating from
	// other SDKs that _do not_ send events from getFeatureFlagPayload calls.
	if c.disabled.Load() {
		return "", ErrSDKDisabled
	}
	result, err := c.GetFeatureFlagResult(flagConfig)
	if err != nil {
		if errors.Is(err, ErrFlagNotFound) {
			return "", nil
		}
		return "", err
	}
	if result.RawPayload == nil {
		return "", nil
	}
	return *result.RawPayload, nil
}

func (c *client) GetFeatureFlag(flagConfig FeatureFlagPayload) (interface{}, error) {
	if c.disabled.Load() {
		return false, ErrSDKDisabled
	}
	result, err := c.GetFeatureFlagResult(flagConfig)
	if err != nil {
		if errors.Is(err, ErrFlagNotFound) {
			return false, nil
		}
		return nil, err
	}
	if result.Variant != nil {
		return *result.Variant, nil
	}
	return result.Enabled, nil
}

func (c *client) GetFeatureFlagResult(flagConfig FeatureFlagPayload) (*FeatureFlagResult, error) {
	if c.disabled.Load() {
		return &FeatureFlagResult{Enabled: false}, ErrSDKDisabled
	}
	return c.getFeatureFlagResultWithContext(context.Background(), flagConfig)
}

func (c *client) getFeatureFlagResultWithContext(ctx context.Context, flagConfig FeatureFlagPayload) (*FeatureFlagResult, error) {
	// Check context before starting
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := flagConfig.validate(); err != nil {
		return nil, err
	}
	if c.featureFlagsPoller == nil && flagConfig.OnlyEvaluateLocally {
		c.warnPersonalAPIKeyMissing("GetFeatureFlagResult")
		return nil, ErrNoSecretKey
	}

	var flagValue interface{}
	var err error
	// Use stack-allocated evalResult to avoid heap pointer allocation on the hot path
	var evalResult featureFlagEvaluationResult
	// payloadStr and variantStr hold values that will be stored in the result struct
	var payloadStr string
	var variantStr string
	var hasPayload, hasVariant bool
	var locallyEvaluated bool
	var hasExperiment *bool
	var minimalFlagCalledEvents bool

	if c.featureFlagsPoller != nil {
		// Evaluate flag once to get both value and payload (avoids double evaluation)
		combined := c.featureFlagsPoller.GetFeatureFlagWithPayload(flagConfig)
		flagValue = combined.value
		locallyEvaluated = combined.locallyEvaluated
		hasExperiment = combined.hasExperiment
		minimalFlagCalledEvents = combined.minimalFlagCalledEvents
		err = combined.err
		evalResult.Value = flagValue
		evalResult.Err = err
		evalResult.FlagFailed = combined.flagFailed
		evalResult.ErrorsWhileComputingFlags = combined.errorsWhileComputingFlags
		if combined.payload != "" {
			payloadStr = combined.payload
			hasPayload = true
		}
		if v, ok := flagValue.(string); ok {
			variantStr = v
			hasVariant = true
		}
	} else {
		// if there's no poller, get the feature flag from the flags endpoint
		c.debugf("getting feature flag from flags endpoint")
		locallyEvaluated = false
		remoteResult := c.getFeatureFlagFromRemote(flagConfig.Key, flagConfig.DistinctId, flagConfig.DeviceId, flagConfig.Groups,
			flagConfig.PersonProperties, flagConfig.GroupProperties, flagConfig.knownAbsentPropertyKeys())
		evalResult = *remoteResult
		flagValue = evalResult.Value
		err = evalResult.Err
		minimalFlagCalledEvents = evalResult.MinimalFlagCalledEvents
		if f, ok := flagValue.(FlagDetail); ok {
			flagValue = f.GetValue()
			evalResult.Value = flagValue
			hasExperiment = f.Metadata.HasExperiment
			ps, payloadErr := decodePayload(f.Metadata.Payload)
			if payloadErr != nil {
				c.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s - %s", flagConfig.Key, payloadErr)
			}
			if ps != "" {
				payloadStr = ps
				hasPayload = true
			}
			if f.Variant != nil {
				variantStr = *f.Variant
				hasVariant = true
			}
		}
	}

	// Check context after flag evaluation
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if *flagConfig.SendFeatureFlagEvents {
		var properties = NewProperties().
			Set("$feature_flag", flagConfig.Key).
			Set("$feature_flag_response", flagValue).
			Set("locally_evaluated", locallyEvaluated)

		if hasExperiment != nil {
			properties.Set("$feature_flag_has_experiment", *hasExperiment)
		}

		if flagConfig.DeviceId != nil {
			properties.Set("$device_id", *flagConfig.DeviceId)
		}

		if evalResult.RequestID != nil {
			properties.Set("$feature_flag_request_id", *evalResult.RequestID)
		}

		if evalResult.EvaluatedAt != nil {
			properties.Set("$feature_flag_evaluated_at", *evalResult.EvaluatedAt)
		}

		if evalResult.FlagDetail != nil {
			properties.Set("$feature_flag_version", evalResult.FlagDetail.Metadata.Version)
			properties.Set("$feature_flag_id", evalResult.FlagDetail.Metadata.ID)
			if evalResult.FlagDetail.Reason != nil {
				properties.Set("$feature_flag_reason", evalResult.FlagDetail.Reason.Description)
			}
		}

		errorString := evalResult.GetErrorString()
		if errorString != "" {
			properties.Set("$feature_flag_error", errorString)
		}

		minimal := shouldMinimizeFlagCalledEvent(minimalFlagCalledEvents, hasExperiment)
		c.captureFlagCalledIfNeeded(flagConfig.DistinctId, flagConfig.Key, flagValue, flagConfig.DeviceId, properties, flagConfig.Groups, minimal)
	}

	if flagValue == nil {
		if evalResult.Err != nil {
			return nil, evalResult.Err
		}
		if evalResult.FlagFailed {
			return nil, errFlagEvaluationFailed(flagConfig.Key)
		}
		return nil, fmt.Errorf("%w: '%s' does not exist or is disabled", ErrFlagNotFound, flagConfig.Key)
	}

	enabled := false
	switch v := flagValue.(type) {
	case bool:
		enabled = v
	case string:
		enabled = v != ""
	}

	// Build result with embedded string storage so RawPayload/Variant pointers
	// reference fields within the same heap allocation (no separate string escapes).
	result := &FeatureFlagResult{
		Key:          flagConfig.Key,
		Enabled:      enabled,
		payloadStore: payloadStr,
		variantStore: variantStr,
	}
	if hasPayload {
		result.RawPayload = &result.payloadStore
	}
	if hasVariant {
		result.Variant = &result.variantStore
	}
	return result, err
}

// captureFlagCalledIfNeeded fires a $feature_flag_called event if the
// (distinctId, key, value, deviceId, groups) tuple has not already been reported
// on this client. Group context is included so group-scoped flags fire a
// separate event for each group a user is evaluated under. The caller is
// responsible for building the full properties dict; this helper only handles
// dedup and enqueue. It is shared by the legacy per-flag evaluation path and
// the FeatureFlagEvaluations snapshot path so both dedupe identically against
// the same per-distinct_id LRU cache. When minimal is true the event is
// serialized in the minimal $feature_flag_called shape.
func (c *client) captureFlagCalledIfNeeded(distinctId, key string, featureFlagResponse interface{}, deviceId *string, properties Properties, groups Groups, minimal bool) {
	c.captureFlagCalledIfNeededWithContext(context.Background(), distinctId, key, featureFlagResponse, deviceId, properties, groups, minimal)
}

func (c *client) captureFlagCalledIfNeededWithContext(ctx context.Context, distinctId, key string, featureFlagResponse interface{}, deviceId *string, properties Properties, groups Groups, minimal bool) {
	deviceIDStr := ""
	if deviceId != nil {
		deviceIDStr = *deviceId
	}
	cacheKey := flagUser{
		distinctID: distinctId,
		flagKey:    key,
		flagValue:  featureFlagResponseCacheKey(featureFlagResponse),
		deviceID:   deviceIDStr,
		groupsRepr: canonicalGroupsRepr(groups),
	}
	if c.distinctIdsFeatureFlagsReported.Contains(cacheKey) {
		return
	}
	if err := c.EnqueueWithContext(ctx, Capture{
		DistinctId:             distinctId,
		Event:                  "$feature_flag_called",
		Properties:             properties,
		Groups:                 groups,
		minimalFlagCalledEvent: minimal,
	}); err == nil {
		c.distinctIdsFeatureFlagsReported.Add(cacheKey, struct{}{})
	}
}

// featureFlagResponseCacheKey returns a stable type-qualified representation
// of a feature flag response value for exposure deduplication.
func featureFlagResponseCacheKey(value interface{}) string {
	return fmt.Sprintf("%T:%v", value, value)
}

// canonicalGroupsRepr returns a JSON string of the sorted key/value pairs of
// the groups map. Two equal maps that were built with keys inserted in a
// different order produce the same string, so they dedupe to one cache entry.
// Empty / nil groups produce an empty string.
func canonicalGroupsRepr(groups Groups) string {
	if len(groups) == 0 {
		return ""
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([][2]interface{}, len(keys))
	for i, k := range keys {
		pairs[i] = [2]interface{}{k, groups[k]}
	}
	b, err := json.Marshal(pairs)
	if err != nil {
		// Fallback to a stable string concat — the JSON encode failure path
		// shouldn't realistically trigger for a map[string]interface{}, but
		// staying deterministic keeps the dedup behavior consistent.
		var sb strings.Builder
		for _, k := range keys {
			sb.WriteString(k)
			sb.WriteString("=")
			sb.WriteString(fmt.Sprintf("%v", groups[k]))
			sb.WriteString(";")
		}
		return sb.String()
	}
	return string(b)
}

func (c *client) GetRemoteConfigPayload(flagKey string) (string, error) {
	if c.disabled.Load() {
		return "", ErrSDKDisabled
	}
	return c.makeRemoteConfigRequest(flagKey)
}

// GetAllFlags returns all flags and their values for a given user
// A flag value is either a boolean or a variant string (for multivariate flags)
// This first attempts local evaluation if a poller exists, otherwise it falls
// back to the flags endpoint
func (c *client) GetAllFlags(flagConfig FeatureFlagPayloadNoKey) (map[string]interface{}, error) {
	if c.disabled.Load() {
		return map[string]interface{}{}, ErrSDKDisabled
	}
	return c.getAllFlagsWithContext(context.Background(), flagConfig)
}

// getAllFlagsWithContext returns all flags and their values for a given user.
// The context can be used to control timeouts and cancellation.
// A flag value is either a boolean or a variant string (for multivariate flags)
func (c *client) getAllFlagsWithContext(ctx context.Context, flagConfig FeatureFlagPayloadNoKey) (map[string]interface{}, error) {
	// Check context before starting
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := flagConfig.validate(); err != nil {
		return nil, err
	}
	if c.featureFlagsPoller == nil && flagConfig.OnlyEvaluateLocally {
		c.warnPersonalAPIKeyMissing("GetAllFlags")
		return nil, ErrNoSecretKey
	}

	var flagsValue map[string]interface{}
	var err error

	if c.featureFlagsPoller != nil {
		// get feature flags from the local definition poller
		flagsValue, err = c.featureFlagsPoller.GetAllFlags(flagConfig)
	} else {
		// if there's no poller, get the feature flags from the flags endpoint
		c.debugf("getting all feature flags from flags endpoint")
		flagsValue, err = c.getAllFeatureFlagsFromRemote(flagConfig.DistinctId, flagConfig.DeviceId, flagConfig.Groups,
			flagConfig.PersonProperties, flagConfig.GroupProperties, flagConfig.knownAbsentPropertyKeys())
	}

	// Check context after operation
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	return flagsValue, err
}

// EvaluateFlagsPayload is the input to Client.EvaluateFlags.
type EvaluateFlagsPayload struct {
	// DistinctId is the user distinct ID to evaluate flags for. It is required
	// unless EvaluateFlagsWithContext can read one from RequestContext.
	DistinctId string
	// DeviceId optionally provides a device_id for remote /flags requests and event deduplication.
	DeviceId *string
	// Groups supplies group identifiers for group-targeted flags.
	Groups Groups
	// PersonProperties overrides person properties used during flag evaluation.
	PersonProperties Properties
	// GroupProperties overrides group properties used during flag evaluation, keyed by group type.
	GroupProperties map[string]Properties
	// PersonPropertyKeysKnownAbsent lists person property keys known to be absent.
	// See FeatureFlagPayload.PersonPropertyKeysKnownAbsent; an invalid list makes
	// EvaluateFlags return a ConfigError without evaluating flags.
	PersonPropertyKeysKnownAbsent []string
	// GroupPropertyKeysKnownAbsent lists, per group type, group property keys known to be absent.
	// See FeatureFlagPayload.GroupPropertyKeysKnownAbsent.
	GroupPropertyKeysKnownAbsent map[string][]string
	// OnlyEvaluateLocally prevents fallback to remote /flags requests. Flags
	// that cannot be resolved from loaded local definitions are omitted, and
	// FeatureFlagEvaluations.UnresolvedFlags lists them with a reason.
	OnlyEvaluateLocally bool
	// DisableGeoIP, when non-nil, overrides the client-level DisableGeoIP for
	// this evaluation only.
	DisableGeoIP *bool
	// FlagKeys restricts local evaluation, the remote request, and the returned
	// snapshot to the named flags. Nil evaluates all flags, while an explicitly
	// empty slice returns an empty snapshot without evaluating flags. A requested
	// key missing from loaded local definitions triggers a /flags fallback unless
	// OnlyEvaluateLocally is true. EvaluateFlags does not cache snapshots, so a
	// key that does not exist remotely can trigger a request on each call.
	// Use FeatureFlagEvaluations.Only to filter an existing snapshot in memory.
	FlagKeys []string
}

func (c *client) EvaluateFlags(payload EvaluateFlagsPayload) (*FeatureFlagEvaluations, error) {
	return c.evaluateFlagsWithContext(context.Background(), payload)
}

func (c *client) EvaluateFlagsWithContext(ctx context.Context, payload EvaluateFlagsPayload) (*FeatureFlagEvaluations, error) {
	return c.evaluateFlagsWithContext(ctx, payload)
}

func (c *client) evaluateFlagsWithContext(ctx context.Context, payload EvaluateFlagsPayload) (*FeatureFlagEvaluations, error) {
	if c.disabled.Load() {
		return emptyFeatureFlagEvaluations, ErrSDKDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if payload.DistinctId == "" {
		if requestContext, ok := RequestContextFromContext(ctx); ok {
			payload.DistinctId = requestContext.DistinctId
		}
	}

	host := c.featureFlagEvaluationsHostWithContext(ctx)

	if payload.DistinctId == "" {
		c.Warnf("EvaluateFlags called without a DistinctId")
		return emptyFeatureFlagEvaluations, ErrNoDistinctID
	}
	if err := validateKnownAbsentPropertyKeys(payload.PersonPropertyKeysKnownAbsent, payload.GroupPropertyKeysKnownAbsent); err != nil {
		return emptyFeatureFlagEvaluations, err
	}
	knownAbsent := newKnownAbsentPropertyKeys(payload.PersonPropertyKeysKnownAbsent, payload.GroupPropertyKeysKnownAbsent)

	if payload.Groups == nil {
		payload.Groups = Groups{}
	}

	if payload.FlagKeys != nil && len(payload.FlagKeys) == 0 {
		return &FeatureFlagEvaluations{
			host:       host,
			distinctId: payload.DistinctId,
			deviceId:   payload.DeviceId,
			groups:     payload.Groups,
			flags:      map[string]evaluatedFlagRecord{},
			accessed:   map[string]struct{}{},
		}, nil
	}

	if payload.PersonProperties == nil {
		payload.PersonProperties = NewProperties()
	}
	if payload.GroupProperties == nil {
		payload.GroupProperties = map[string]Properties{}
	}

	disableGeoIP := c.GetDisableGeoIP()
	if payload.DisableGeoIP != nil {
		disableGeoIP = *payload.DisableGeoIP
	}

	records := make(map[string]evaluatedFlagRecord)
	failedRecords := make(map[string]evaluatedFlagRecord)
	locallyEvaluated := make(map[string]struct{})
	unresolved := make(map[string]UnresolvedFlagReason)
	fallbackToRemote := true

	if c.featureFlagsPoller != nil {
		fallbackToRemote = c.populateLocalEvaluations(records, locallyEvaluated, unresolved, payload, knownAbsent)
	} else if payload.OnlyEvaluateLocally {
		c.warnPersonalAPIKeyMissing("EvaluateFlags")
		return emptyFeatureFlagEvaluations, ErrNoSecretKey
	}

	var requestId string
	var evaluatedAt *int64
	var errorsWhileComputing bool
	var quotaLimited bool

	// remoteErr is returned alongside the snapshot when the /flags request
	// fails, so callers still get any locally-evaluated flags collected above.
	var remoteErr error
	if fallbackToRemote && !payload.OnlyEvaluateLocally {
		flagsResponse, err := c.decider.makeFlagsRequest(
			payload.DistinctId,
			payload.DeviceId,
			payload.Groups,
			payload.PersonProperties,
			payload.GroupProperties,
			knownAbsent,
			disableGeoIP,
			payload.FlagKeys,
		)
		if err != nil {
			remoteErr = err
		} else if flagsResponse != nil {
			requestId = flagsResponse.RequestId
			evaluatedAt = flagsResponse.EvaluatedAt
			errorsWhileComputing = flagsResponse.ErrorsWhileComputingFlags
			quotaLimited = c.isFeatureFlagsQuotaLimited(flagsResponse)
			if !quotaLimited {
				requestedFlagKeys := make(map[string]struct{}, len(payload.FlagKeys))
				for _, key := range payload.FlagKeys {
					requestedFlagKeys[key] = struct{}{}
				}
				for key, detail := range flagsResponse.Flags {
					if len(requestedFlagKeys) > 0 {
						if _, requested := requestedFlagKeys[key]; !requested {
							continue
						}
					}
					if _, alreadyLocal := locallyEvaluated[key]; alreadyLocal {
						continue
					}
					record := recordFromFlagDetail(detail, flagsResponse.MinimalFlagCalledEvents, c.Logger)
					if flagDetailFailed(detail) {
						failedRecords[key] = record
						continue
					}
					records[key] = record
				}
			}
		}
	}

	// A flag the remote fallback resolved has a value, so it is not unresolved.
	for key := range unresolved {
		if _, resolved := records[key]; resolved {
			delete(unresolved, key)
		}
	}

	return &FeatureFlagEvaluations{
		host:                 host,
		distinctId:           payload.DistinctId,
		deviceId:             payload.DeviceId,
		groups:               payload.Groups,
		flags:                records,
		failedFlags:          failedRecords,
		unresolved:           unresolved,
		requestId:            requestId,
		evaluatedAt:          evaluatedAt,
		errorsWhileComputing: errorsWhileComputing,
		quotaLimited:         quotaLimited,
		accessed:             map[string]struct{}{},
	}, remoteErr
}

// populateLocalEvaluations fills records with locally-resolved flags and
// unresolved with the reason of each flag local evaluation found inconclusive.
// It returns whether the caller should fall back to a remote /flags request to
// fill in the rest. The local-evaluation loop here mirrors
// FeatureFlagsPoller.GetAllFlags but stores the rich record needed to power
// $feature_flag_called events with locally_evaluated=true.
func (c *client) populateLocalEvaluations(records map[string]evaluatedFlagRecord, locallyEvaluated map[string]struct{}, unresolved map[string]UnresolvedFlagReason, payload EvaluateFlagsPayload, knownAbsent *knownAbsentPropertyKeys) bool {
	poller := c.featureFlagsPoller
	state, err := poller.getLoadedState()
	if err != nil {
		return true
	}
	featureFlags := state.featureFlags
	if len(featureFlags) == 0 {
		return true
	}

	flagKeyFilter := map[string]struct{}{}
	missingFlagKeys := map[string]struct{}{}
	for _, k := range payload.FlagKeys {
		flagKeyFilter[k] = struct{}{}
		missingFlagKeys[k] = struct{}{}
	}

	cohorts := state.cohorts
	fallbackToRemote := false
	minimalFlagCalledEvents := state.minimalFlagCalledEvents
	const localReason = "Evaluated locally"

	for _, storedFlag := range featureFlags {
		if len(flagKeyFilter) > 0 {
			if _, ok := flagKeyFilter[storedFlag.Key]; !ok {
				continue
			}
			delete(missingFlagKeys, storedFlag.Key)
		}
		value, err := poller.computeFlagLocally(
			storedFlag,
			payload.DistinctId,
			payload.DeviceId,
			payload.Groups,
			payload.PersonProperties,
			payload.GroupProperties,
			knownAbsent,
			cohorts,
			state,
		)
		if err != nil {
			c.debugf("Unable to compute flag '%s' locally - %s", storedFlag.Key, err)
			if reason, ok := unresolvedReasonOf(err); ok {
				unresolved[storedFlag.Key] = reason
			}
			fallbackToRemote = true
			continue
		}

		record := evaluatedFlagRecord{
			Key:                     storedFlag.Key,
			LocallyEvaluated:        true,
			HasExperiment:           storedFlag.HasExperiment,
			MinimalFlagCalledEvents: minimalFlagCalledEvents,
			Reason:                  ptrString(localReason),
		}
		switch v := value.(type) {
		case bool:
			record.Enabled = v
		case string:
			record.Enabled = true
			variant := v
			record.Variant = &variant
		default:
			record.Enabled = false
		}

		if record.Enabled {
			variantKey := "true"
			if record.Variant != nil {
				variantKey = *record.Variant
			}
			if rawPayload, ok := storedFlag.Filters.Payloads[variantKey]; ok {
				s, payloadErr := decodePayload(rawPayload)
				if payloadErr != nil {
					c.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s - %s", storedFlag.Key, payloadErr)
				}
				if s != "" {
					payloadStr := s
					record.Payload = &payloadStr
				}
			}
		}

		records[storedFlag.Key] = record
		locallyEvaluated[storedFlag.Key] = struct{}{}
	}

	return fallbackToRemote || len(missingFlagKeys) > 0
}

// recordFromFlagDetail builds an evaluatedFlagRecord from a FlagDetail.
// minimalFlagCalledEvents is the gate from the /flags response the detail
// came from.
func recordFromFlagDetail(detail FlagDetail, minimalFlagCalledEvents bool, logger Logger) evaluatedFlagRecord {
	record := evaluatedFlagRecord{
		Key:                     detail.Key,
		Enabled:                 detail.Enabled,
		Variant:                 detail.Variant,
		HasExperiment:           detail.Metadata.HasExperiment,
		MinimalFlagCalledEvents: minimalFlagCalledEvents,
	}
	unreadable := flagDetailUnreadable(detail)
	if flagDetailFailed(detail) || unreadable {
		record.Enabled = false
		errStr := FeatureFlagErrorEvaluationFailed
		record.Error = &errStr
	}
	// An unreadable record has no metadata, so its ID and version are unknown.
	if !unreadable {
		id := detail.Metadata.ID
		record.ID = &id
		version := detail.Metadata.Version
		record.Version = &version
	}
	if detail.Reason != nil {
		reason := detail.Reason.Description
		record.Reason = &reason
	}
	if record.Error != nil {
		return record
	}
	s, payloadErr := decodePayload(detail.Metadata.Payload)
	if payloadErr != nil && logger != nil {
		logger.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s - %s", detail.Key, payloadErr)
	}
	if s != "" {
		payloadStr := s
		record.Payload = &payloadStr
	}
	return record
}

func ptrString(s string) *string { return &s }

// featureFlagEvaluationsHostWithContext wires the snapshot's callbacks to this client.
func (c *client) featureFlagEvaluationsHostWithContext(ctx context.Context) featureFlagEvaluationsHost {
	return featureFlagEvaluationsHost{
		captureFlagCalledIfNeeded: func(distinctId, key string, featureFlagResponse interface{}, deviceId *string, properties Properties, groups Groups, minimal bool) {
			c.captureFlagCalledIfNeededWithContext(ctx, distinctId, key, featureFlagResponse, deviceId, properties, groups, minimal)
		},
		disabled: c.disabled.Load,
		logger:   c.Logger,
	}
}

// IsEnabled reports whether the client can send data. It returns false while
// the client is disabled and after Close.
func (c *client) IsEnabled() bool { return !c.closed.Load() && !c.disabled.Load() }

// Emails returns the client's transactional email API.
func (c *client) Emails() Emails { return c.emails }

// Close gracefully shuts down the client, flushing any pending messages.
// If ShutdownTimeout is set to a positive duration, Close waits up to that
// duration for in-flight requests to complete. Otherwise, it waits indefinitely.
// Close is safe to call multiple times; subsequent calls return ErrClosed.
func (c *client) Close() error {
	if c.ShutdownTimeout <= 0 {
		// Zero or negative timeout means wait indefinitely (backward compatible)
		return c.CloseWithContext(context.Background())
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.ShutdownTimeout)
	defer cancel()
	return c.CloseWithContext(ctx)
}

// CloseWithContext gracefully shuts down the client with the provided context.
// The context can be used to control the shutdown deadline. If the context
// is cancelled before shutdown completes, in-flight requests may be aborted.
// CloseWithContext is safe to call multiple times; subsequent calls return ErrClosed.
func (c *client) CloseWithContext(ctx context.Context) error {
	var err error
	alreadyClosed := true

	c.closeOnce.Do(func() {
		alreadyClosed = false
		if c.featureFlagsPoller != nil {
			c.featureFlagsPoller.beginShutdown()
		}
		// Mark as closed to fast-fail new Enqueue calls. Under the write lock so
		// every in-flight send finishes first and every later one sees it.
		c.sendMu.Lock()
		c.closed.Store(true)
		c.sendMu.Unlock()
		c.emails.close()

		// Signal every lane's loop to stop and drain
		close(c.quit)

		// Read the AI lane only after marking closed. aiLane re-checks closed
		// after starting, so a lane started concurrently with this either
		// appears here and gets drained, or declines to accept the message.
		//
		// Do blocks while another goroutine is mid-initialization, so a lane
		// started concurrently is visible below rather than outliving Close. On
		// an unused lane this only marks the Once done, which is harmless: the
		// client is already closed, so aiLane returns nil regardless.
		c.aiOnce.Do(func() {})
		lanes := []*lane{c.analytics}
		if ai := c.ai.Load(); ai != nil {
			lanes = append(lanes, ai)
		}

		// Both lanes share one deadline: the caller asked for the client to be
		// closed within it, not for each lane to get it in turn.
		timedOut := false
		for _, l := range lanes {
			if timedOut {
				<-l.shutdown
				continue
			}
			select {
			case <-l.shutdown:
				c.debugf("%s: shutdown completed successfully", l.cfg.name)
			case <-ctx.Done():
				// Timeout exceeded - cancel client context to abort in-flight requests
				c.cancel()
				err = fmt.Errorf("shutdown timeout: %w", ctx.Err())
				c.Warnf("shutdown timeout exceeded, some messages may be lost")
				timedOut = true
				// Wait for shutdown to acknowledge cancellation
				<-l.shutdown
			}
		}

		// Once, after every lane is done. shutdownPoller closes a channel with
		// no guard, so a per-lane shutdown would panic on the second lane.
		if c.featureFlagsPoller != nil {
			c.featureFlagsPoller.shutdownPoller(ctx)
			// The poller shares the deadline; outliving it is a shutdown timeout.
			if !timedOut && ctx.Err() != nil {
				c.cancel()
				err = fmt.Errorf("shutdown timeout: %w", ctx.Err())
				c.Warnf("shutdown timeout exceeded, some messages may be lost")
			}
		}

		if emailsErr := c.emails.drain(ctx); emailsErr != nil && err == nil {
			err = fmt.Errorf("shutdown timeout: %w", emailsErr)
			c.Warnf("shutdown timeout exceeded, some email requests were aborted")
		}
	})

	if alreadyClosed {
		return ErrClosed
	}
	return err
}

// processBatch handles a single batch with guaranteed counter decrement.
// It receives the batch from the channel and processes it.
func (c *client) processBatch(l *lane) {
	// Receive batch from channel - this also "releases" the semaphore slot
	batch, ok := <-l.batches
	if !ok {
		// Channel closed during shutdown
		l.inFlight.Add(-1)
		return
	}

	// CRITICAL: defer ensures counter decrements on ANY exit path
	// (success, JSON error, HTTP error, panic, context cancellation)
	defer l.inFlight.Add(-1)
	defer l.completeDelivery(batch.done)

	// Recover from panics to prevent goroutine death without cleanup
	defer func() {
		if err := recover(); err != nil {
			c.Errorf("%s: panic in batch processor: %v", l.cfg.name, err)
			c.notifyLocalFailure(l, batch.msgs, fmt.Errorf("panic: %v", err))
		}
	}()

	c.send(l, batch)
}

// sendBatch attempts to enqueue a batch for processing.
// Returns true if successful, false if the queue is full after waiting for
// BatchSubmitTimeout (default 100ms). This backpressure smoothing allows
// in-flight requests to complete during transient latency spikes, reducing data loss.
// Set BatchSubmitTimeout to a negative value for non-blocking behavior.
//
// On success, spawns a goroutine to process the batch. The batches channel
// acts as both a queue and concurrency limiter.
func (c *client) sendBatch(l *lane, batch preparedBatch) bool {
	batch.done = l.trackDelivery()
	l.inFlight.Add(1)

	// Try without a timer first: select picks randomly among ready cases, so an
	// already-fired timer could otherwise drop a batch the queue has room for.
	select {
	case l.batches <- batch:
		go c.processBatch(l)
		return true
	default:
	}

	// Negative timeout = non-blocking (immediate drop when queue is full)
	if c.BatchSubmitTimeout < 0 {
		l.inFlight.Add(-1)
		l.completeDelivery(batch.done)
		return false
	}

	// Blocking send with timeout - allows in-flight requests to complete during latency spikes
	timer := time.NewTimer(c.BatchSubmitTimeout)
	select {
	case l.batches <- batch:
		timer.Stop()
		go c.processBatch(l)
		return true
	case <-timer.C:
		l.inFlight.Add(-1)
		l.completeDelivery(batch.done)
		return false
	}
}

// awaitDrain polls until all in-flight batches complete or context times out.
func (c *client) awaitDrain(l *lane, ctx context.Context) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for l.inFlight.Load() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// continue polling
		}
	}
	c.debugf("%s: all in-flight batches completed", l.cfg.name)
	return nil
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}

	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}

	if t, err := http.ParseTime(value); err == nil {
		delay := t.Sub(now)
		if delay <= 0 {
			return 0, false
		}
		return delay, true
	}

	return 0, false
}

// loop processes messages from the msgs channel, batches them by size,
// and spawns goroutines to send batches.
func (c *client) loop(l *lane) {
	defer close(l.batches) // prevent any pending receives from blocking
	defer close(l.shutdown)

	var pending preparedBatch
	var batchSize int

	tick := time.NewTicker(c.Interval)
	defer tick.Stop()

	// Helper to create and send a batch
	flushBatch := func() bool {
		if len(pending.data) == 0 {
			return true
		}
		batch := c.refitBatch(l, pending)
		if len(batch.data) == 0 {
			return true
		}
		if !c.sendBatch(l, batch) {
			c.Errorf("%s: sending batch failed - %s", l.cfg.name, ErrTooManyRequests)
			c.notifyLocalFailure(l, batch.msgs, ErrTooManyRequests)
			return false
		}
		for _, r := range batch.removals {
			if r != nil {
				c.warnContentRemoved(l, r)
			}
		}
		return true
	}

	// Helper to reset batch state
	resetBatch := func() {
		pending, batchSize = preparedBatch{}, 0
	}

	// Helper to process a single message: validate, batch, flush if needed.
	// Returns false if message was rejected (oversized).
	processMessage := func(prepared preparedMessage) bool {
		prepared, fits := c.shrinkToLimit(l, prepared)
		if !fits {
			return false
		}
		msgSize := len(prepared.data)
		if prepared.removal != nil {
			// The batch keeps the caller's message, content included, until
			// its callback runs, so it counts toward the batch at full size.
			msgSize = prepared.removal.before
		}

		if batchSize+msgSize > l.cfg.maxBatchBytes && len(pending.data) > 0 {
			flushBatch()
			resetBatch()
		}

		pending.add(prepared)
		batchSize += msgSize

		if len(pending.data) >= c.BatchSize {
			flushBatch()
			resetBatch()
		}
		return true
	}

	for {
		select {
		case prepared := <-l.msgs:
			if !processMessage(prepared) {
				continue
			}
			c.debugf("%s: buffer (%d/%d, %d bytes)", l.cfg.name, len(pending.data), c.BatchSize, batchSize)

		case reply := <-l.flushRequests:
			// Bound the drain to the queue observed at this barrier. Continual
			// producers must not keep this flush cycle open indefinitely.
			queued := len(l.msgs)
			for i := 0; i < queued; i++ {
				processMessage(<-l.msgs)
			}
			flushBatch()
			resetBatch()
			// Buffered reply: a cancelled caller never blocks the batch loop.
			reply <- l.pendingDeliveries()

		case <-tick.C:
			if len(pending.data) > 0 {
				c.debugf("interval flush – sending %d messages", len(pending.data))
				flushBatch()
				resetBatch()
			}

		case <-c.quit:
			c.debugf("shutdown requested – draining messages")

			// Close msgs channel to stop accepting new messages
			close(l.msgs)

			// Drain remaining messages using same logic as normal processing
			for prepared := range l.msgs {
				processMessage(prepared)
			}

			// Flush any remaining messages
			if len(pending.data) > 0 {
				c.debugf("flushing final batch of %d messages", len(pending.data))
				flushBatch()
			}

			// Wait for in-flight batches to complete
			if err := c.awaitDrain(l, c.ctx); err != nil {
				c.Warnf("%s: shutdown timeout, %d batches still in flight", l.cfg.name, l.inFlight.Load())
			}

			c.debugf("shutdown complete")
			return
		}
	}
}

func (c *client) debugf(format string, args ...interface{}) {
	c.Logger.Debugf(format, args...)
}

func (c *client) warnPersonalAPIKeyMissing(method string) {
	c.Warnf("PostHog secret key is not configured; %s requires a SecretKey.", method)
}

func (c *client) Errorf(format string, args ...interface{}) {
	c.Logger.Errorf(format, args...)
}

func (c *client) Warnf(format string, args ...interface{}) {
	c.Logger.Warnf(format, args...)
}

func (c *client) notifySuccess(msgs []APIMessage) {
	if c.Callback != nil {
		for _, m := range msgs {
			c.Callback.Success(m)
		}
	}
}

// notifyLocalFailure reports a drop the SDK made itself, tagged with the lane.
func (c *client) notifyLocalFailure(l *lane, msgs []APIMessage, err error) {
	c.notifyFailure(msgs, &CaptureLocalError{Endpoint: l.cfg.path, Err: err})
}

func (c *client) notifyFailure(msgs []APIMessage, err error) {
	if c.Callback != nil {
		for _, m := range msgs {
			c.Callback.Failure(m, err)
		}
	}
}

func (c *client) getFeatureVariants(distinctId string, groups Groups, personProperties Properties, groupProperties map[string]Properties) (map[string]interface{}, error) {
	return c.getFeatureVariantsWithOptions(distinctId, groups, personProperties, groupProperties, nil)
}

func (c *client) getFeatureVariantsWithOptions(distinctId string, groups Groups, personProperties Properties, groupProperties map[string]Properties, options *SendFeatureFlagsOptions) (map[string]interface{}, error) {
	if c.featureFlagsPoller == nil {
		c.warnPersonalAPIKeyMissing("Capture.SendFeatureFlags")
		return nil, ErrNoSecretKey
	}

	var deviceId *string
	var knownAbsent *knownAbsentPropertyKeys
	onlyEvaluateLocally := false
	if options != nil {
		if err := validateKnownAbsentPropertyKeys(options.PersonPropertyKeysKnownAbsent, options.GroupPropertyKeysKnownAbsent); err != nil {
			return nil, err
		}
		deviceId = options.DeviceId
		onlyEvaluateLocally = options.OnlyEvaluateLocally
		knownAbsent = newKnownAbsentPropertyKeys(options.PersonPropertyKeysKnownAbsent, options.GroupPropertyKeysKnownAbsent)
	}

	// Prefer local evaluation and only fall back to a remote /flags request for flags
	// that can't be computed locally. OnlyEvaluateLocally keeps this strictly local.
	return c.featureFlagsPoller.getFeatureFlagVariantsWithFallback(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent, onlyEvaluateLocally)
}

func (c *client) makeRemoteConfigRequest(flagKey string) (string, error) {
	if flagKey == "" || flagKey == "." || flagKey == ".." {
		return "", fmt.Errorf("remote config requires a non-empty, non-dot flag key, got %q", flagKey)
	}

	hostURL, err := url.Parse(c.Config.secretKeyHost())
	if err != nil {
		return "", fmt.Errorf("parsing URL: %v", err)
	}

	// Set RawPath so the escaped key goes out as one segment instead of being re-split on '/'.
	parsedURL := hostURL.JoinPath("api/projects/@current/feature_flags")
	rawPath := parsedURL.EscapedPath() + "/" + url.PathEscape(flagKey) + "/remote_config"
	if parsedURL.Path, err = url.PathUnescape(rawPath); err != nil {
		return "", fmt.Errorf("building URL: %v", err)
	}
	parsedURL.RawPath = rawPath

	secretKey := c.Config.effectiveSecretKey()
	if secretKey == "" {
		c.warnPersonalAPIKeyMissing("GetRemoteConfigPayload")
		return "", ErrNoSecretKey
	}

	q := parsedURL.Query()
	q.Set("token", c.key)
	parsedURL.RawQuery = q.Encode()

	req, err := http.NewRequest("GET", parsedURL.String(), nil)
	if err != nil {
		return "", fmt.Errorf("creating request: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+secretKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "posthog-go/"+Version)

	res, err := c.secretKeyHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("sending request: %v", err)
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code from %s: %d", parsedURL.String(), res.StatusCode)
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		return "", fmt.Errorf("error reading response from /remote_config/: %v", err)
	}

	var responseData string
	if err := json.Unmarshal(resBody, &responseData); err != nil {
		return "", fmt.Errorf("error parsing JSON response from /remote_config/: %v", err)
	}
	return responseData, nil
}

// isFeatureFlagsQuotaLimited checks if feature flags are quota limited in the flags response
func (c *client) isFeatureFlagsQuotaLimited(flagsResponse *FlagsResponse) bool {
	return isFeatureFlagsQuotaLimited(flagsResponse, c.Logger)
}

func isFeatureFlagsQuotaLimited(flagsResponse *FlagsResponse, logger Logger) bool {
	if flagsResponse == nil {
		return false
	}
	for _, limitedFeature := range flagsResponse.QuotaLimited {
		if limitedFeature == "feature_flags" {
			logger.Warnf("[FEATURE FLAGS] PostHog feature flags quota limited. Learn more about billing limits at https://posthog.com/docs/billing/limits-alerts")
			return true
		}
	}
	return false
}

func (c *client) getFeatureFlagFromRemote(key string, distinctId string, deviceId *string, groups Groups, personProperties Properties,
	groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys) *featureFlagEvaluationResult {

	result := &featureFlagEvaluationResult{
		Value: nil,
	}

	flagsResponse, err := c.decider.makeFlagsRequest(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent, c.GetDisableGeoIP(), nil)

	if err != nil {
		result.Err = err
		return result
	}

	if flagsResponse == nil {
		return result
	}

	result.RequestID = &flagsResponse.RequestId
	result.EvaluatedAt = flagsResponse.EvaluatedAt
	result.ErrorsWhileComputingFlags = flagsResponse.ErrorsWhileComputingFlags
	result.QuotaLimited = c.isFeatureFlagsQuotaLimited(flagsResponse)
	result.MinimalFlagCalledEvents = flagsResponse.MinimalFlagCalledEvents

	if result.QuotaLimited {
		return result
	}

	if flagDetail, ok := flagsResponse.Flags[key]; ok {
		// If the flag failed evaluation due to a transient server error,
		// don't return the incorrect enabled=false value
		if flagDetailFailed(flagDetail) {
			result.FlagFailed = true
		} else {
			result.Value = flagDetail
			result.FlagMissing = false
			// An unreadable record has no metadata for the event to report.
			if flagDetailUnreadable(flagDetail) {
				result.FlagFailed = true
			} else {
				result.FlagDetail = &flagDetail
			}
		}
	} else {
		result.FlagMissing = true
	}

	return result
}

func (c *client) getAllFeatureFlagsFromRemote(distinctId string, deviceId *string, groups Groups, personProperties Properties, groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys) (map[string]interface{}, error) {
	flagsResponse, err := c.decider.makeFlagsRequest(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent, c.GetDisableGeoIP(), nil)
	if err != nil {
		return nil, err
	}

	if c.isFeatureFlagsQuotaLimited(flagsResponse) {
		return map[string]interface{}{}, nil
	}

	if flagsResponse.FeatureFlags == nil {
		return map[string]interface{}{}, nil
	}
	values := make(map[string]interface{}, len(flagsResponse.FeatureFlags))
	copyEvaluatedFlagValues(values, flagsResponse)
	return values, nil
}
