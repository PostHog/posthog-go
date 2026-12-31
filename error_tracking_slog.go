package posthog

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
)

// SlogCaptureHandler wraps a slog.Handler and mirrors qualifying records
// to PostHog error tracking using client.Enqueue(Exception{...}).
type SlogCaptureHandler struct {
	next   slog.Handler
	client EnqueueClient
	cfg    captureConfig
	// attrs holds the attributes added with WithAttrs (logger.With), each one
	// nested under the groups that were open when it was added.
	attrs []slog.Attr
	// groups holds the group names opened with WithGroup, outermost first.
	groups []string
}

// NewSlogCaptureHandler wraps next and mirrors qualifying slog records to PostHog.
//
// The next parameter receives all records as your normal handler. The client
// parameter receives captured Exception messages. The opts parameters customize
// capture level, distinct ID resolution, stack traces, descriptions, fingerprints,
// and extra properties.
//
// By default, records at slog.LevelWarn and above qualify, stack traces skip 5
// frames, and descriptions are extracted from the "err" or "error" attribute
// with "<no linked error>" as the fallback. The default distinct ID function
// returns "", which drops every record before EnqueueWithContext runs, even
// inside NewRequestContextMiddleware. Pass WithDistinctIDFn to capture records.
//
// You typically wrap your existing handler:
//
//	client, err := posthog.NewWithConfig(...)
//	// error handling and `defer client.Close()` call
//	base := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
//	logger := slog.New(posthog.NewSlogCaptureHandler(base, client,
//		posthog.WithDistinctIDFn(func(ctx context.Context, r slog.Record) string {
//			if rc, ok := posthog.RequestContextFromContext(ctx); ok && rc.DistinctId != "" {
//				return rc.DistinctId
//			}
//			return "service-backend"
//		}),
//	))
func NewSlogCaptureHandler(next slog.Handler, client EnqueueClient, opts ...SlogOption) *SlogCaptureHandler {
	cfg := defaultCaptureConfig()
	for _, opt := range opts {
		opt(&cfg)
	}
	return &SlogCaptureHandler{next: next, client: client, cfg: cfg}
}

// Enabled reports whether either the wrapped handler or PostHog capture wants records at level.
func (h *SlogCaptureHandler) Enabled(ctx context.Context, level slog.Level) bool {
	// Ensure we get called for capture-level records even if the base doesn't log them.
	if level >= h.cfg.minCaptureLevel {
		return true
	}

	return h.next.Enabled(ctx, level)
}

// Handle forwards the record to the wrapped handler and captures qualifying records as exceptions.
// Enqueue errors are ignored so logging remains non-intrusive.
func (h *SlogCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	// Always forward to the wrapped handler first.
	var err error
	if h.next.Enabled(ctx, r.Level) {
		err = h.next.Handle(ctx, r)
	}

	// Then, non-intrusively mirror to PostHog if configured.
	if h.client == nil || r.Level < h.cfg.minCaptureLevel {
		return err
	}
	// The callbacks below read the record, which holds only the attributes of
	// the log call. Give them the attributes added with logger.With as well.
	r = h.withHandlerAttrs(r)
	distinctID := h.cfg.distinctID(ctx, r)
	if distinctID == "" {
		return err
	}

	// The handler owns $exception_level and $exception_source, so they win over
	// the configured properties. Copy those first: the function may return a
	// map it reuses.
	properties := NewProperties().
		Merge(h.cfg.properties(ctx, r)).
		Set(propertyExceptionLevel, slogExceptionLevel(r.Level)).
		Set(propertyExceptionSource, exceptionSourceSlog)
	ex := Exception{
		DistinctId: distinctID,
		Timestamp:  r.Time,
		ExceptionList: []ExceptionItem{
			{
				Type:  r.Message,
				Value: h.cfg.descriptionExtractor.ExtractDescription(r),
				// A log record turned into an exception, with a stack taken here.
				Mechanism:  boundaryMechanism(exceptionMechanismLogger, true, true),
				Stacktrace: h.cfg.stackTraceExtractor.GetStackTrace(h.cfg.skip),
			},
		},
		ExceptionFingerprint: h.cfg.fingerprint(ctx, r),
		Properties:           properties,
	}
	if provider, ok := h.cfg.stackTraceExtractor.(DebugImageProvider); ok {
		ex.DebugImages = provider.GetDebugImages()
	}
	_ = enqueueWithContext(ctx, h.client, ex) // ignore enqueue error to keep logging safe

	return err
}

// WithAttrs returns a handler with attrs applied to the wrapped handler.
// Captured exceptions also see attrs, nested under the handler's open groups.
func (h *SlogCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	added := attrs
	if len(attrs) > 0 {
		for i := len(h.groups) - 1; i >= 0; i-- {
			added = []slog.Attr{{Key: h.groups[i], Value: slog.GroupValue(added...)}}
		}
	}
	return &SlogCaptureHandler{
		next:   h.next.WithAttrs(attrs),
		client: h.client,
		cfg:    h.cfg,
		attrs:  append(h.attrs[:len(h.attrs):len(h.attrs)], added...),
		groups: h.groups,
	}
}

// WithGroup returns a handler with name applied to the wrapped handler's group.
func (h *SlogCaptureHandler) WithGroup(name string) slog.Handler {
	groups := h.groups
	if name != "" {
		groups = append(h.groups[:len(h.groups):len(h.groups)], name)
	}
	return &SlogCaptureHandler{
		next:   h.next.WithGroup(name),
		client: h.client,
		cfg:    h.cfg,
		attrs:  h.attrs,
		groups: groups,
	}
}

// withHandlerAttrs returns r with the attributes added with WithAttrs after its
// own attributes. The log call's own attributes come first and are kept as they
// are, so callbacks that stop at the first match, such as ErrorExtractor, still
// find them first. An attribute added with WithAttrs is left out when the log
// call, or a later WithAttrs call, sets the same key. Inside groups, this
// applies to each attribute of the group.
func (h *SlogCaptureHandler) withHandlerAttrs(r slog.Record) slog.Record {
	if len(h.attrs) == 0 {
		return r
	}
	merged := r.Clone()
	seen := slogKeys{}
	r.Attrs(func(a slog.Attr) bool {
		seen.add(a)
		return true
	})
	for i := len(h.attrs) - 1; i >= 0; i-- {
		for _, a := range seen.unset(h.attrs[i : i+1]) {
			merged.AddAttrs(a)
			seen.add(a)
		}
	}
	return merged
}

// slogKeys is the set of keys that attributes set. A group maps to the keys set
// inside it, any other value maps to nil. The keys of an unnamed group belong to
// the enclosing level, as slog inlines them, and empty groups set no key.
type slogKeys map[string]slogKeys

func (k slogKeys) add(attrs ...slog.Attr) {
	for _, a := range attrs {
		value := a.Value.Resolve()
		if value.Kind() != slog.KindGroup {
			k[a.Key] = nil
			continue
		}
		if a.Key == "" {
			k.add(value.Group()...)
			continue
		}
		group, found := k[a.Key]
		if found && group == nil {
			continue
		}
		if !found {
			group = slogKeys{}
		}
		group.add(value.Group()...)
		if len(group) > 0 {
			k[a.Key] = group
		}
	}
}

// unset returns the attributes whose key is not in k. A group that is in k keeps
// only its attributes that are not.
func (k slogKeys) unset(attrs []slog.Attr) []slog.Attr {
	var kept []slog.Attr
	for _, a := range attrs {
		value := a.Value.Resolve()
		group, found := k[a.Key]
		if value.Kind() == slog.KindGroup && a.Key == "" {
			group, found = k, true
		}
		if !found {
			kept = append(kept, a)
			continue
		}
		if value.Kind() != slog.KindGroup || group == nil {
			continue
		}
		if children := group.unset(value.Group()); len(children) > 0 {
			kept = append(kept, slog.Attr{Key: a.Key, Value: slog.GroupValue(children...)})
		}
	}
	return kept
}

// SlogAttrsAsProperties is a convenience implementation of the fn passed to
// WithPropertiesFn. It copies every slog.Record attribute into a Properties
// map, resolving LogValuer values and converting groups to nested maps.
// SlogCaptureHandler passes a record that also holds the attributes added
// with logger.With, nested under the groups opened with logger.WithGroup,
// after the log call's own attributes.
//
// Usage: posthog.WithPropertiesFn(posthog.SlogAttrsAsProperties)
//
// Note: this ships all attrs to PostHog. Make sure none contain sensitive
// data, or write a filtering fn instead.
func SlogAttrsAsProperties(_ context.Context, r slog.Record) Properties {
	props := NewProperties()
	r.Attrs(func(a slog.Attr) bool {
		addSlogProperty(props, a)
		return true
	})
	return props
}

func addSlogProperty(props Properties, attr slog.Attr) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}
	if attr.Value.Kind() != slog.KindGroup {
		props.Set(attr.Key, attr.Value.Any())
		return
	}
	if attr.Key == "" {
		// slog inlines the attributes of an unnamed group.
		for _, child := range attr.Value.Group() {
			addSlogProperty(props, child)
		}
		return
	}
	// A record can hold several groups with the same key, so add to an existing
	// group. Copy it first: it may be a map the caller logged, which must not
	// be changed.
	group := NewProperties()
	if existing, ok := props[attr.Key].(Properties); ok {
		for k, v := range existing {
			group[k] = v
		}
	}
	for _, child := range attr.Value.Group() {
		addSlogProperty(group, child)
	}
	if len(group) > 0 {
		props.Set(attr.Key, group)
	}
}

// DescriptionExtractor defines the interface for extracting a human-readable
// description from a slog.Record for use in exception capture.
//
// Implementations should always return a non-empty string; returning an empty
// string will prevent the error from being captured.
type DescriptionExtractor interface {
	// ExtractDescription returns the ExceptionItem.Value to use for a slog record.
	ExtractDescription(r slog.Record) string
}

// ErrorExtractor implements DescriptionExtractor by scanning a slog.Record
// for attributes containing an error.
//
// ErrorKeys specifies the list of attribute keys (case-insensitive) to check.
// The first matching attribute with an error value is returned as the
// description. If no matching error is found, the Fallback is returned.
type ErrorExtractor struct {
	// ErrorKeys are attribute keys to inspect for error values, case-insensitively.
	ErrorKeys []string
	// Fallback is returned when no matching error attribute is found.
	Fallback string
}

// ExtractDescription returns the first matching error string from the slog record or Fallback.
func (e ErrorExtractor) ExtractDescription(r slog.Record) string {
	var found error

	normalisedKeys := make([]string, len(e.ErrorKeys))
	for i, k := range e.ErrorKeys {
		normalisedKeys[i] = strings.ToLower(k)
	}

	r.Attrs(func(a slog.Attr) bool {
		for _, errorKey := range normalisedKeys {
			if strings.ToLower(a.Key) == errorKey {
				if v := e.errorFromValue(a.Value); v != nil {
					found = v
					return false
				}
			}
		}
		return true
	})
	if found != nil {
		return found.Error()
	}

	return e.Fallback
}

func (e ErrorExtractor) errorFromValue(v slog.Value) error {
	switch v.Kind() {
	case slog.KindAny:
		any := v.Any()
		if any == nil {
			return nil
		}
		// A typed nil pointer is a non-nil interface, but its Error or
		// Unwrap method may dereference the receiver.
		if value := reflect.ValueOf(any); value.Kind() == reflect.Pointer && value.IsNil() {
			return nil
		}
		// direct error
		if err, ok := any.(error); ok && err != nil {
			return err
		}
		// common wrappers
		type unwrappable interface{ Unwrap() error }
		if c, ok := any.(unwrappable); ok {
			if err := c.Unwrap(); err != nil {
				value := reflect.ValueOf(err)
				if value.Kind() != reflect.Pointer || !value.IsNil() {
					return err
				}
			}
		}

		return nil
	case slog.KindGroup:
		for _, ga := range v.Group() {
			if err := e.errorFromValue(ga.Value); err != nil {
				return err
			}
		}

		return nil
	case slog.KindLogValuer:
		return e.errorFromValue(v.Resolve())
	default:
		return nil
	}
}
