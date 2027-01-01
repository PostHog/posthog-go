package posthoglaravel

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/posthog/posthog-go/v2"
)

// contextClient applies the PostHog context of a Laravel context to what it
// sends.
type contextClient struct {
	posthog.Client
	ctx context.Context
}

var (
	_ posthog.Disabler     = contextClient{}
	_ posthog.FlagReloader = contextClient{}
)

func (c contextClient) Enqueue(msg posthog.Message) error {
	return c.EnqueueWithContext(c.ctx, msg)
}

func (c contextClient) EnqueueWithContext(ctx context.Context, msg posthog.Message) error {
	ctx, msg = prepare(ctx, msg)
	return posthog.EnqueueWithContext(ctx, c.Client, msg)
}

func (c contextClient) EnqueueAI(msg posthog.Message) error {
	return c.EnqueueAIWithContext(c.ctx, msg)
}

func (c contextClient) EnqueueAIWithContext(ctx context.Context, msg posthog.Message) error {
	ctx, msg = prepare(ctx, msg)
	return posthog.EnqueueAIWithContext(ctx, c.Client, msg)
}

func (c contextClient) EvaluateFlags(payload posthog.EvaluateFlagsPayload) (*posthog.FeatureFlagEvaluations, error) {
	return c.EvaluateFlagsWithContext(c.ctx, payload)
}

func (c contextClient) EvaluateFlagsWithContext(ctx context.Context, payload posthog.EvaluateFlagsPayload) (*posthog.FeatureFlagEvaluations, error) {
	ctx = withoutAnonymousOption(WithContext(ctx), payload.DistinctId)
	return posthog.EvaluateFlagsWithContext(ctx, c.Client, payload)
}

func (c contextClient) Disable() {
	if client, ok := c.Client.(posthog.Disabler); ok {
		client.Disable()
	}
}

func (c contextClient) Enable() {
	if client, ok := c.Client.(posthog.Disabler); ok {
		client.Enable()
	}
}

func (c contextClient) IsEnabled() bool {
	client, ok := c.Client.(posthog.Disabler)
	return ok && client.IsEnabled()
}

func (c contextClient) ReloadFeatureFlagsWithContext(ctx context.Context) error {
	if client, ok := c.Client.(posthog.FlagReloader); ok {
		return client.ReloadFeatureFlagsWithContext(ctx)
	}
	return c.Client.ReloadFeatureFlags()
}

// prepare restores ctx's PostHog context, decides whether its anonymous
// visitor is who msg is for, and links exceptions to the active span.
func prepare(ctx context.Context, msg posthog.Message) (context.Context, posthog.Message) {
	ctx = WithContext(ctx)
	switch m := msg.(type) {
	case posthog.Capture:
		ctx = withoutAnonymousOption(ctx, strings.TrimSpace(m.DistinctId))
	case *posthog.Capture:
		if m != nil {
			ctx = withoutAnonymousOption(ctx, strings.TrimSpace(m.DistinctId))
		}
	case posthog.Exception:
		ctx = withoutAnonymousOption(ctx, strings.TrimSpace(m.DistinctId))
		return ctx, withTrace(ctx, m)
	case *posthog.Exception:
		if m != nil {
			ctx = withoutAnonymousOption(ctx, strings.TrimSpace(m.DistinctId))
			return ctx, withTrace(ctx, *m)
		}
	}
	return ctx, msg
}

// withTrace adds the $trace_id and $span_id of the active span, unless the
// event or its request context names either.
func withTrace(ctx context.Context, exception posthog.Exception) posthog.Exception {
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() {
		return exception
	}
	requestContext, _ := posthog.RequestContextFromContext(ctx)
	for _, properties := range []posthog.Properties{exception.Properties, requestContext.Properties} {
		for _, key := range []string{"$trace_id", "$span_id"} {
			if _, ok := properties[key]; ok {
				return exception
			}
		}
	}
	exception.Properties = posthog.NewProperties().Merge(exception.Properties).
		Set("$trace_id", span.TraceID().String()).
		Set("$span_id", span.SpanID().String())
	return exception
}
