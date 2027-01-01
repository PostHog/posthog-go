package posthoglaravel

import (
	"context"
	"encoding/json"

	"go.laravel.com/log"

	"github.com/posthog/posthog-go/v2"
)

const (
	optionPersonProfile = "process_person_profile"

	// hiddenKey is the hidden Laravel context value that carries the PostHog
	// context into queued jobs, out of the logs.
	hiddenKey = "posthog"
)

// visitorProperties stay out of job payloads, which Laravel stores.
var visitorProperties = []string{"$ip", "$user_agent", "$raw_user_agent"}

// anonymousKey holds the distinct ID of an anonymous posthog-js visitor. Only
// events for that ID are personless.
type anonymousKey struct{}

type carriedContext struct {
	DistinctID  string             `json:"distinct_id,omitempty"`
	SessionID   string             `json:"session_id,omitempty"`
	Properties  posthog.Properties `json:"properties,omitempty"`
	Options     posthog.Options    `json:"options,omitempty"`
	AnonymousID string             `json:"anonymous_distinct_id,omitempty"`
}

// MarshalJSON drops the properties and options that JSON can't hold, which
// would otherwise stop Laravel from dispatching the job.
func (c carriedContext) MarshalJSON() ([]byte, error) {
	type plain carriedContext
	data, err := json.Marshal(plain(c))
	if err != nil {
		c.Properties, c.Options = encodable(c.Properties), encodable(c.Options)
		data, err = json.Marshal(plain(c))
	}
	return data, err
}

func encodable[M ~map[string]any](values M) M {
	kept := M{}
	for key, value := range values {
		if _, err := json.Marshal(value); err == nil {
			kept[key] = value
		}
	}
	return kept
}

// attach returns ctx with requestContext in place of any it had, for captures
// made with it and for the jobs it dispatches. While PostHog is disabled, the
// jobs' payloads don't carry it.
func attach(ctx context.Context, requestContext posthog.RequestContext, anonymousID string) context.Context {
	ctx = posthog.WithFreshRequestContext(ctx, requestContext)
	ctx = context.WithValue(ctx, anonymousKey{}, anonymousID)
	if !serviceOf(ctx).Sends() {
		return ctx
	}

	carried := carriedContext{
		DistinctID:  requestContext.DistinctId,
		SessionID:   requestContext.SessionId,
		Properties:  posthog.NewProperties().Merge(requestContext.Properties),
		Options:     requestContext.Options,
		AnonymousID: anonymousID,
	}
	for _, key := range visitorProperties {
		delete(carried.Properties, key)
	}
	return log.WithHidden(ctx, hiddenKey, carried)
}

func anonymousID(ctx context.Context) string {
	id, _ := ctx.Value(anonymousKey{}).(string)
	return id
}

// WithContext returns ctx with the PostHog request context of the request that
// dispatched the current queued job. The client from [From] does this itself,
// so call it only for other code that reads posthog.RequestContextFromContext,
// such as another client. A ctx that has a PostHog request context, such as a
// request's or its background work's, is returned unchanged.
func WithContext(ctx context.Context) context.Context {
	if _, ok := posthog.RequestContextFromContext(ctx); ok {
		return ctx
	}
	carried, ok := log.Hidden[carriedContext](ctx, hiddenKey)
	if !ok {
		return ctx
	}
	return attach(ctx, posthog.RequestContext{
		DistinctId: carried.DistinctID,
		SessionId:  carried.SessionID,
		Properties: carried.Properties,
		Options:    carried.Options,
	}, carried.AnonymousID)
}

// withAnyContext is WithContext for the events this package captures, which
// are personless when nothing says who they're for.
func withAnyContext(ctx context.Context) context.Context {
	ctx = WithContext(ctx)
	if _, ok := posthog.RequestContextFromContext(ctx); !ok {
		ctx = posthog.WithFreshRequestContext(ctx, posthog.RequestContext{})
	}
	return ctx
}

// withoutAnonymousOption returns ctx without the personless option of an
// anonymous visitor when distinctID, or ctx's own ID when it's empty, is
// someone else.
func withoutAnonymousOption(ctx context.Context, distinctID string) context.Context {
	anonymous := anonymousID(ctx)
	if anonymous == "" {
		return ctx
	}
	requestContext, _ := posthog.RequestContextFromContext(ctx)
	if distinctID == "" {
		distinctID = requestContext.DistinctId
	}
	if distinctID == anonymous {
		return ctx
	}
	delete(requestContext.Options, optionPersonProfile)
	return posthog.WithFreshRequestContext(ctx, requestContext)
}
