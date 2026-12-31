package posthog

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	// HeaderPostHogDistinctID is the HTTP header used to propagate a PostHog distinct ID.
	HeaderPostHogDistinctID = "X-PostHog-Distinct-Id"
	// HeaderPostHogSessionID is the HTTP header used to propagate a PostHog session ID.
	HeaderPostHogSessionID = "X-PostHog-Session-Id"

	propertyProcessPersonProfile = "$process_person_profile"
	propertySessionID            = "$session_id"
	propertyWindowID             = "$window_id"
	propertyCurrentURL           = "$current_url"
	propertyRequestMethod        = "$request_method"
	propertyRequestPath          = "$request_path"
	propertyUserAgent            = "$user_agent"
	propertyIP                   = "$ip"
	propertyResponseStatusCode   = "$response_status_code"
	propertyExceptionSource      = "$exception_source"

	maxRequestContextValueLength = 1000
)

type requestContextKey struct{}

// RequestContext carries request-scoped PostHog metadata that is applied to events enqueued with
// EnqueueWithContext.
//
// DistinctId and SessionId usually come from PostHog tracing headers (see WithCaptureTracingHeaders). Properties usually contain safe
// request metadata such as $current_url, $request_method, $request_path, $user_agent, and $ip.
type RequestContext struct {
	// DistinctId is the request-scoped user distinct ID. It fills a missing
	// DistinctId on Capture, Exception and GroupIdentify events. It never changes
	// the ids of an Identify or an Alias.
	DistinctId string
	// SessionId is the request-scoped PostHog session ID. It is set as the
	// $session_id property of every event except GroupIdentify before
	// BeforeSend, unless the event has its own. A $session_id in Properties
	// wins over it.
	SessionId string
	// Properties are request-scoped properties for every event type.
	// They fill in before BeforeSend, only for keys the event left unset, so
	// BeforeSend sees them and can change or remove them. They win over
	// Config.SuperProperties. A $process_person_profile in them never
	// reaches an identify-style event; see Options.
	Properties Properties
	// Options are request-scoped capture options for every event type.
	// They fill in before BeforeSend, only for options the event left missing or
	// nil, so BeforeSend sees them and can change them. They win over
	// Config.SuperOptions. They never set process_person_profile on an
	// identify-style event whose distinct ID the SDK did not generate; see
	// Options.
	Options Options
}

// WithRequestContext returns a child context with PostHog request metadata attached. Existing PostHog
// request context values are inherited: non-empty DistinctId and SessionId override the parent values,
// and Properties and Options are merged with child values taking precedence.
func WithRequestContext(ctx context.Context, requestContext RequestContext) context.Context {
	return withRequestContext(ctx, requestContext, false)
}

// WithFreshRequestContext returns a child context with PostHog request metadata attached without inheriting
// any existing PostHog request context from the parent.
func WithFreshRequestContext(ctx context.Context, requestContext RequestContext) context.Context {
	return withRequestContext(ctx, requestContext, true)
}

func withRequestContext(ctx context.Context, requestContext RequestContext, fresh bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	var base RequestContext
	if !fresh {
		base, _ = RequestContextFromContext(ctx)
	}

	merged := RequestContext{
		DistinctId: sanitizeRequestContextValue(base.DistinctId),
		SessionId:  sanitizeRequestContextValue(base.SessionId),
		Properties: cloneRequestProperties(base.Properties),
		Options:    layerOptions(base.Options, requestContext.Options),
	}

	if distinctID := sanitizeRequestContextValue(requestContext.DistinctId); distinctID != "" {
		merged.DistinctId = distinctID
	}
	if sessionID := sanitizeRequestContextValue(requestContext.SessionId); sessionID != "" {
		merged.SessionId = sessionID
	}
	if len(requestContext.Properties) > 0 {
		if merged.Properties == nil {
			merged.Properties = NewProperties()
		}
		for key, value := range requestContext.Properties {
			if key == "" {
				continue
			}
			merged.Properties[key] = sanitizePropertyValue(value)
		}
	}

	return context.WithValue(ctx, requestContextKey{}, merged)
}

// RequestContextFromContext returns the PostHog request metadata attached to ctx, if any.
func RequestContextFromContext(ctx context.Context) (RequestContext, bool) {
	if ctx == nil {
		return RequestContext{}, false
	}
	requestContext, ok := ctx.Value(requestContextKey{}).(RequestContext)
	if !ok {
		return RequestContext{}, false
	}
	return RequestContext{
		DistinctId: sanitizeRequestContextValue(requestContext.DistinctId),
		SessionId:  sanitizeRequestContextValue(requestContext.SessionId),
		Properties: cloneRequestProperties(requestContext.Properties),
		Options:    cloneMessageOptions(requestContext.Options),
	}, true
}

// RequestContextOptions configures NewRequestContextMiddleware.
type RequestContextOptions struct {
	// CaptureTracingHeaders controls whether X-PostHog-Distinct-Id and X-PostHog-Session-Id
	// are read into request-scoped analytics context. It defaults to true in NewRequestContextMiddleware.
	// Any client can set these headers, so they only fill a missing distinct ID or session ID and must
	// never be used for authentication. When disabled, the middleware still attaches request metadata
	// to the request context.
	CaptureTracingHeaders bool

	// CapturePanics controls whether NewRequestContextMiddleware captures downstream panics as
	// PostHog exception events before re-panicking. It defaults to false.
	CapturePanics bool

	// PanicCaptureClient receives panic exception events when CapturePanics is enabled.
	PanicCaptureClient EnqueueClient
}

// RequestContextOption customizes request context middleware.
type RequestContextOption func(*RequestContextOptions)

// WithCaptureTracingHeaders configures whether request context middleware reads PostHog tracing headers.
func WithCaptureTracingHeaders(enabled bool) RequestContextOption {
	return func(options *RequestContextOptions) {
		options.CaptureTracingHeaders = enabled
	}
}

// WithCapturePanics configures request context middleware to capture downstream panics as
// PostHog exception events using client, then re-panic with the original value.
// Captured panic events set $exception_source to "go.http_recover_middleware",
// $exception_level to "error", a "middleware" mechanism with handled false, and
// $response_status_code to the written 4xx/5xx status, or 500 when no error status was
// written yet.
func WithCapturePanics(client EnqueueClient) RequestContextOption {
	return func(options *RequestContextOptions) {
		options.CapturePanics = client != nil
		options.PanicCaptureClient = client
	}
}

func defaultRequestContextOptions() RequestContextOptions {
	return RequestContextOptions{CaptureTracingHeaders: true}
}

// NewRequestContextMiddleware wraps an http.Handler with PostHog request-context extraction.
//
// The middleware always attaches safe request metadata to r.Context(). By default it also reads
// X-PostHog-Distinct-Id and X-PostHog-Session-Id into request-scoped analytics context;
// WithCaptureTracingHeaders(false) turns that off. Use
// EnqueueWithContext(r.Context(), ...) for captures inside the request so this metadata is applied.
func NewRequestContextMiddleware(next http.Handler, opts ...RequestContextOption) http.Handler {
	options := defaultRequestContextOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next == nil {
			return
		}
		if r == nil {
			return
		}

		requestContext := ExtractRequestContext(r, options.CaptureTracingHeaders)
		ctx := WithFreshRequestContext(r.Context(), requestContext)
		req := r.WithContext(ctx)

		if !options.CapturePanics {
			next.ServeHTTP(w, req)
			return
		}

		statusWriter := newResponseStatusWriter(w)
		completed := false
		defer func() {
			if completed {
				return
			}

			panicStack := debug.Stack()
			panicValue := recover()
			if panicValue == nil {
				return
			}
			capturePanic(ctx, options.PanicCaptureClient, panicValue, statusWriter.statusCode, panicStack)
			panic(panicValue)
		}()

		next.ServeHTTP(wrapResponseStatusWriter(statusWriter), req)
		completed = true
	})
}

// ExtractRequestContext extracts sanitized PostHog request context from an HTTP request. Request metadata
// is always extracted. Tracing headers are only read when captureTracingHeaders is true.
func ExtractRequestContext(r *http.Request, captureTracingHeaders bool) RequestContext {
	if r == nil {
		return RequestContext{Properties: NewProperties()}
	}

	properties := NewProperties()
	addPropertyIfPresent(properties, propertyCurrentURL, currentURL(r))
	addPropertyIfPresent(properties, propertyRequestMethod, r.Method)
	addPropertyIfPresent(properties, propertyRequestPath, requestPath(r))
	addPropertyIfPresent(properties, propertyUserAgent, r.Header.Get("User-Agent"))
	addPropertyIfPresent(properties, propertyIP, remoteIP(r))

	var distinctID, sessionID string
	if captureTracingHeaders {
		distinctID = sanitizeRequestContextValue(r.Header.Get(HeaderPostHogDistinctID))
		sessionID = sanitizeRequestContextValue(r.Header.Get(HeaderPostHogSessionID))
	}

	return RequestContext{
		DistinctId: distinctID,
		SessionId:  sessionID,
		Properties: properties,
	}
}

// captureContext holds what the request context gives one event. The identity,
// including the session ID, is resolved first because the event and the
// personless decision depend on it. fillEvent adds the other properties and the
// options after SDK enrichment and before BeforeSend.
type captureContext struct {
	distinctID                    string
	sessionID                     interface{}
	hasSessionID                  bool
	properties                    Properties
	options                       Options
	generatedPersonlessDistinctID bool
}

// blankAsMissing returns "" for an empty or whitespace-only id, which PostHog
// would drop as missing, and the id unchanged otherwise.
func blankAsMissing(id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	return id
}

// groupIdentifyDistinctID picks the $groupidentify distinct ID: the caller's,
// then the request context's, then "$<type>_<key>". PostHog creates a person
// for each new distinct ID, so it is never random.
func groupIdentifyDistinctID(ctx context.Context, msg GroupIdentify) string {
	if id := blankAsMissing(msg.DistinctId); id != "" {
		return id
	}
	if requestContext, ok := RequestContextFromContext(ctx); ok {
		if id := blankAsMissing(requestContext.DistinctId); id != "" {
			return id
		}
	}
	return groupDistinctID(msg.Type, msg.Key)
}

// eventDistinctID returns the event's distinct ID, else the request context's,
// else "". A zero RequestContext stands for a missing one.
func eventDistinctID(distinctID string, requestContext RequestContext) string {
	if id := blankAsMissing(distinctID); id != "" {
		return id
	}
	return blankAsMissing(requestContext.DistinctId)
}

// resolveCaptureContext resolves the event's distinct ID from the event or the
// request context, and generates a personless one when neither has it.
func resolveCaptureContext(ctx context.Context, distinctID string, fieldType string) (captureContext, error) {
	requestContext, hasRequestContext := RequestContextFromContext(ctx)
	resolvedDistinctID := eventDistinctID(distinctID, requestContext)
	isPersonless := false
	if resolvedDistinctID == "" {
		if !hasRequestContext {
			return captureContext{}, FieldError{
				Type:  fieldType,
				Name:  "DistinctId",
				Value: distinctID,
			}
		}
		resolvedDistinctID = makeUUID("")
		isPersonless = true
	}

	properties := contextProperties(requestContext)
	sessionID, hasSessionID := properties[propertySessionID]
	if hasSessionID {
		properties = NewProperties().Merge(properties)
		delete(properties, propertySessionID)
	}

	return captureContext{
		distinctID:                    resolvedDistinctID,
		sessionID:                     sessionID,
		hasSessionID:                  hasSessionID,
		properties:                    properties,
		options:                       requestContext.Options,
		generatedPersonlessDistinctID: isPersonless,
	}, nil
}

// requestContextLayers returns the request context's properties and options for
// a message that keeps its own identity: Identify, Alias and GroupIdentify. The
// session ID is left out when withSession is false, because a session's person
// follows the distinct ID of the session's events and a group's distinct ID is
// not that person.
func requestContextLayers(ctx context.Context, withSession bool) (Properties, Options) {
	requestContext, ok := RequestContextFromContext(ctx)
	if !ok {
		return nil, nil
	}
	properties := contextProperties(requestContext)
	if !withSession {
		delete(properties, propertySessionID)
	}
	return properties, requestContext.Options
}

// withSessionID returns properties with the request context's session ID when
// the event has none. A nil session ID is kept, so it still blocks a default.
// It copies properties instead of writing the caller's map.
func (cc captureContext) withSessionID(properties Properties) Properties {
	if !cc.hasSessionID {
		return properties
	}
	if _, exists := properties[propertySessionID]; exists {
		return properties
	}
	return NewProperties().Merge(properties).Set(propertySessionID, cc.sessionID)
}

// fillEvent fills only the keys that the event left unset. The request context
// fills first, then the client defaults, then the personless option.
func (cc captureContext) fillEvent(properties Properties, options Options, defaultProperties Properties, defaultOptions Options) (Properties, Options) {
	var personless Options
	if cc.generatedPersonlessDistinctID {
		// A generated distinct ID would otherwise create a new person for every event.
		personless = Options{optionProcessPersonProfile: false}
	}
	return fillProperties(properties, cc.properties, defaultProperties),
		fillOptions(options, cc.options, defaultOptions, personless)
}

// layerOptions merges option maps into a new map, later layers overriding
// earlier ones. A nil value means unset, so it never replaces an earlier value.
// It returns nil when no layer sets an option.
func layerOptions(layers ...Options) Options {
	var merged Options
	for _, layer := range layers {
		for key, value := range layer {
			if current, set := merged[key]; set && !isNilValue(current) && isNilValue(value) {
				continue
			}
			if merged == nil {
				merged = NewOptions()
			}
			merged[key] = value
		}
	}
	return merged
}

func contextProperties(requestContext RequestContext) Properties {
	merged := cloneRequestProperties(requestContext.Properties)
	if requestContext.SessionId != "" {
		if merged == nil {
			merged = NewProperties()
		}
		if _, exists := merged[propertySessionID]; !exists {
			merged[propertySessionID] = requestContext.SessionId
		}
	}
	return merged
}

func cloneRequestProperties(properties Properties) Properties {
	if len(properties) == 0 {
		return nil
	}
	cloned := make(Properties, len(properties))
	for key, value := range properties {
		cloned[key] = value
	}
	return cloned
}

func sanitizePropertyValue(value interface{}) interface{} {
	if value == nil {
		return nil
	}
	if stringValue, ok := value.(string); ok {
		return sanitizeRequestContextValue(stringValue)
	}
	return value
}

func addPropertyIfPresent(properties Properties, key, value string) {
	if value = sanitizeRequestContextValue(value); value != "" {
		properties.Set(key, value)
	}
}

func sanitizeRequestContextValue(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}

	builder := strings.Builder{}
	builder.Grow(len(value))
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			continue
		}
		builder.WriteRune(character)
	}

	sanitized := strings.TrimSpace(builder.String())
	if sanitized == "" {
		return ""
	}
	runes := []rune(sanitized)
	if len(runes) > maxRequestContextValueLength {
		return string(runes[:maxRequestContextValueLength])
	}
	return sanitized
}

func currentURL(r *http.Request) string {
	scheme := requestScheme(r)
	host := requestHost(r)
	if scheme == "" || host == "" {
		return ""
	}
	return scheme + "://" + host + requestPath(r)
}

func requestScheme(r *http.Request) string {
	if r.URL != nil && r.URL.Scheme != "" {
		return r.URL.Scheme
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func requestHost(r *http.Request) string {
	if r.Host != "" {
		return r.Host
	}
	if r.URL != nil {
		return r.URL.Host
	}
	return ""
}

func requestPath(r *http.Request) string {
	if r.URL == nil {
		return ""
	}
	path := r.URL.EscapedPath()
	if path == "" && r.URL.Path != "" {
		path = r.URL.Path
	}
	return path
}

func remoteIP(r *http.Request) string {
	if r.RemoteAddr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// EnqueueWithContext queues a message and applies any PostHog request context attached to ctx.
// Use this from HTTP handlers with r.Context() when NewRequestContextMiddleware is installed.
//
// A Capture or Exception with no distinct ID, on the message or in the request context, is
// sent as a personless event by default when ctx has a request context attached and client
// is a client from New or NewWithConfig. The SDK generates a UUID as the distinct ID and
// fills an unset process_person_profile option with false. Event options, request-context
// options and Config.SuperOptions take precedence over this default, and BeforeSend
// can change it.
// Without a request context, an empty DistinctId returns an error, as it does from Enqueue.
// A custom EnqueueClient without EnqueueWithContext receives the message unchanged.
func EnqueueWithContext(ctx context.Context, client EnqueueClient, msg Message) error {
	return enqueueWithContext(ctx, client, msg)
}

// EnqueueAIWithContext queues a message for the dedicated AI capture endpoint and applies any
// PostHog request context attached to ctx. It is EnqueueWithContext for the AI lane, and takes
// the full Client because only a real client has an AI lane, so an AI event never silently
// falls back to the analytics endpoint.
func EnqueueAIWithContext(ctx context.Context, client Client, msg Message) error {
	if client == nil {
		return fmt.Errorf("posthog: nil enqueue client")
	}
	if contextClient, ok := client.(interface {
		EnqueueAIWithContext(context.Context, Message) error
	}); ok {
		return contextClient.EnqueueAIWithContext(ctx, msg)
	}
	return client.EnqueueAI(msg)
}

// EvaluateFlagsWithContext evaluates feature flags and uses the request-scoped distinct ID attached
// to ctx when payload.DistinctId is empty. It does not generate personless IDs: feature flag
// evaluation requires a stable distinct ID and returns ErrNoDistinctID if neither payload nor ctx has one.
func EvaluateFlagsWithContext(ctx context.Context, client Client, payload EvaluateFlagsPayload) (*FeatureFlagEvaluations, error) {
	if client == nil {
		return emptyFeatureFlagEvaluations, fmt.Errorf("posthog: nil client")
	}
	if contextClient, ok := client.(interface {
		EvaluateFlagsWithContext(context.Context, EvaluateFlagsPayload) (*FeatureFlagEvaluations, error)
	}); ok {
		return contextClient.EvaluateFlagsWithContext(ctx, payload)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if payload.DistinctId == "" {
		if requestContext, ok := RequestContextFromContext(ctx); ok {
			payload.DistinctId = requestContext.DistinctId
		}
	}
	return client.EvaluateFlags(payload)
}

func enqueueWithContext(ctx context.Context, client EnqueueClient, msg Message) error {
	if client == nil {
		return fmt.Errorf("posthog: nil enqueue client")
	}
	if contextClient, ok := client.(interface {
		EnqueueWithContext(context.Context, Message) error
	}); ok {
		return contextClient.EnqueueWithContext(ctx, msg)
	}
	return client.Enqueue(msg)
}

func capturePanic(ctx context.Context, client EnqueueClient, panicValue interface{}, statusCode int, panicStack []byte) {
	defer func() {
		// Panic capture runs while the host application is already panicking. Any SDK,
		// callback, or client panic here must not replace the original application panic.
		_ = recover()
	}()

	if client == nil {
		return
	}
	if statusCode < http.StatusBadRequest {
		statusCode = http.StatusInternalServerError
	}

	stacktrace, debugImages, synthetic := stackTraceFromDebugStack(panicStack)
	// The panic escapes the handler and the middleware re-panics it, so it is
	// unhandled at the request boundary. The server keeps running: level error.
	exception := Exception{
		Properties: NewProperties().
			Set(propertyResponseStatusCode, statusCode).
			Set(propertyExceptionLevel, exceptionLevelError).
			Set(propertyExceptionSource, exceptionSourceHTTPRecoverMiddle),
		ExceptionList: []ExceptionItem{{
			Type:       "panic",
			Value:      fmt.Sprint(panicValue),
			Mechanism:  boundaryMechanism(exceptionMechanismMiddleware, false, synthetic),
			Stacktrace: stacktrace,
		}},
		DebugImages: debugImages,
	}

	_ = enqueueWithContext(ctx, client, exception)
}

// stackTraceFromDebugStack returns the panicking goroutine's stack. When the
// stack can't be parsed it takes the current stack instead and reports it as
// synthetic.
func stackTraceFromDebugStack(stack []byte) (*ExceptionStacktrace, []DebugImage, bool) {
	frames := parseDebugStackFrames(stack)
	if len(frames) == 0 {
		// The extractor fallback can emit "native" frames, which need the
		// referenced debug images alongside them.
		extractor := DefaultStackTraceExtractor{InAppDecider: SimpleInAppDecider}
		return extractor.GetStackTrace(4), extractor.GetDebugImages(), true
	}

	return &ExceptionStacktrace{
		Type:   "raw",
		Frames: frames,
	}, nil, false
}

func parseDebugStackFrames(stack []byte) []StackFrame {
	lines := strings.Split(string(stack), "\n")
	frames := make([]StackFrame, 0, len(lines)/2)
	include := false

	for i := 1; i+1 < len(lines); i += 2 {
		function := strings.TrimSpace(lines[i])
		if function == "" {
			continue
		}
		if strings.HasPrefix(function, "panic(") {
			include = true
			continue
		}
		if !include {
			continue
		}

		filename, lineNo, ok := parseDebugStackFileLine(lines[i+1])
		if !ok {
			continue
		}

		function = debugStackFunctionName(function)
		frames = append(frames, StackFrame{
			Filename:  filename,
			LineNo:    lineNo,
			Function:  function,
			InApp:     SimpleInAppDecider(runtime.Frame{File: filename, Function: function}),
			Synthetic: false,
			Platform:  "go",
		})
	}

	// debug.Stack prints innermost first; reverse to the canonical wire order
	// shared across PostHog SDKs (matching GetStackTrace): outermost (entry
	// point) first, panic site last.
	for i, j := 0, len(frames)-1; i < j; i, j = i+1, j-1 {
		frames[i], frames[j] = frames[j], frames[i]
	}

	return frames
}

// debugStackFunctionName reduces a debug.Stack function line to the function
// name. The argument values it drops differ between otherwise identical panics,
// and so can the goroutine number on the "created by" line.
func debugStackFunctionName(line string) string {
	if name, ok := strings.CutPrefix(line, "created by "); ok {
		name, _, _ = strings.Cut(name, " in goroutine ")
		return name
	}
	// Argument lists never contain "(", so the last one opens them.
	if i := strings.LastIndexByte(line, '('); i > 0 && strings.HasSuffix(line, ")") {
		return line[:i]
	}
	return line
}

func parseDebugStackFileLine(line string) (string, int, bool) {
	fileLine := strings.TrimSpace(line)
	if fileLine == "" {
		return "", 0, false
	}
	if idx := strings.Index(fileLine, " +"); idx >= 0 {
		fileLine = fileLine[:idx]
	}
	colon := strings.LastIndex(fileLine, ":")
	if colon <= 0 || colon == len(fileLine)-1 {
		return "", 0, false
	}
	lineNo, err := strconv.Atoi(fileLine[colon+1:])
	if err != nil {
		return "", 0, false
	}
	return fileLine[:colon], lineNo, true
}

type responseStatusWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	flusher     http.Flusher
	hijacker    http.Hijacker
	pusher      http.Pusher
	readerFrom  io.ReaderFrom
}

func newResponseStatusWriter(w http.ResponseWriter) *responseStatusWriter {
	statusWriter := &responseStatusWriter{ResponseWriter: w, statusCode: http.StatusOK}
	if flusher, ok := w.(http.Flusher); ok {
		statusWriter.flusher = flusher
	}
	if hijacker, ok := w.(http.Hijacker); ok {
		statusWriter.hijacker = hijacker
	}
	if pusher, ok := w.(http.Pusher); ok {
		statusWriter.pusher = pusher
	}
	if readerFrom, ok := w.(io.ReaderFrom); ok {
		statusWriter.readerFrom = readerFrom
	}
	return statusWriter
}

func (w *responseStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *responseStatusWriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.statusCode = statusCode
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *responseStatusWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(data)
}

const (
	responseStatusFlusherFlag = 1 << iota
	responseStatusHijackerFlag
	responseStatusPusherFlag
	responseStatusReaderFromFlag
)

func wrapResponseStatusWriter(w *responseStatusWriter) http.ResponseWriter {
	flags := 0
	if w.flusher != nil {
		flags |= responseStatusFlusherFlag
	}
	if w.hijacker != nil {
		flags |= responseStatusHijackerFlag
	}
	if w.pusher != nil {
		flags |= responseStatusPusherFlag
	}
	if w.readerFrom != nil {
		flags |= responseStatusReaderFromFlag
	}

	switch flags {
	case responseStatusFlusherFlag:
		return &responseStatusWriterFlusher{w}
	case responseStatusHijackerFlag:
		return &responseStatusWriterHijacker{w}
	case responseStatusPusherFlag:
		return &responseStatusWriterPusher{w}
	case responseStatusReaderFromFlag:
		return &responseStatusWriterReaderFrom{w}
	case responseStatusFlusherFlag | responseStatusHijackerFlag:
		return &responseStatusWriterFlusherHijacker{w}
	case responseStatusFlusherFlag | responseStatusPusherFlag:
		return &responseStatusWriterFlusherPusher{w}
	case responseStatusFlusherFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterFlusherReaderFrom{w}
	case responseStatusHijackerFlag | responseStatusPusherFlag:
		return &responseStatusWriterHijackerPusher{w}
	case responseStatusHijackerFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterHijackerReaderFrom{w}
	case responseStatusPusherFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterPusherReaderFrom{w}
	case responseStatusFlusherFlag | responseStatusHijackerFlag | responseStatusPusherFlag:
		return &responseStatusWriterFlusherHijackerPusher{w}
	case responseStatusFlusherFlag | responseStatusHijackerFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterFlusherHijackerReaderFrom{w}
	case responseStatusFlusherFlag | responseStatusPusherFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterFlusherPusherReaderFrom{w}
	case responseStatusHijackerFlag | responseStatusPusherFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterHijackerPusherReaderFrom{w}
	case responseStatusFlusherFlag | responseStatusHijackerFlag | responseStatusPusherFlag | responseStatusReaderFromFlag:
		return &responseStatusWriterFlusherHijackerPusherReaderFrom{w}
	default:
		return w
	}
}

type responseStatusWriterFlusher struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusher) Flush() { w.flusher.Flush() }

type responseStatusWriterHijacker struct{ *responseStatusWriter }

func (w *responseStatusWriterHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}

type responseStatusWriterPusher struct{ *responseStatusWriter }

func (w *responseStatusWriterPusher) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}

type responseStatusWriterReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterFlusherHijacker struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherHijacker) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}

type responseStatusWriterFlusherPusher struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherPusher) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherPusher) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}

type responseStatusWriterFlusherReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherReaderFrom) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterHijackerPusher struct{ *responseStatusWriter }

func (w *responseStatusWriterHijackerPusher) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterHijackerPusher) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}

type responseStatusWriterHijackerReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterHijackerReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterHijackerReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterPusherReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterPusherReaderFrom) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}
func (w *responseStatusWriterPusherReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterFlusherHijackerPusher struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherHijackerPusher) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherHijackerPusher) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterFlusherHijackerPusher) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}

type responseStatusWriterFlusherHijackerReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherHijackerReaderFrom) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherHijackerReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterFlusherHijackerReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterFlusherPusherReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherPusherReaderFrom) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherPusherReaderFrom) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}
func (w *responseStatusWriterFlusherPusherReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterHijackerPusherReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterHijackerPusherReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterHijackerPusherReaderFrom) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}
func (w *responseStatusWriterHijackerPusherReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}

type responseStatusWriterFlusherHijackerPusherReaderFrom struct{ *responseStatusWriter }

func (w *responseStatusWriterFlusherHijackerPusherReaderFrom) Flush() { w.flusher.Flush() }
func (w *responseStatusWriterFlusherHijackerPusherReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijacker.Hijack()
}
func (w *responseStatusWriterFlusherHijackerPusherReaderFrom) Push(target string, opts *http.PushOptions) error {
	return w.pusher.Push(target, opts)
}
func (w *responseStatusWriterFlusherHijackerPusherReaderFrom) ReadFrom(reader io.Reader) (int64, error) {
	return w.readerFrom.ReadFrom(reader)
}
