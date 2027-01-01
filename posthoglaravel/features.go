package posthoglaravel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	laravel "go.laravel.com"
	"go.laravel.com/feature"

	"github.com/posthog/posthog-go/v2"
)

// maxConcurrentEvaluations limits the /flags requests of feature.Load.
const maxConcurrentEvaluations = 8

// featureStore reads Laravel's features from PostHog feature flags, with
// FEATURE_STORE=posthog. A scope's flags are evaluated for the ID in its key,
// such as 42 in User|42. A flag PostHog doesn't return, and every scope
// without an ID, falls back to the feature's own function.
type featureStore struct{}

var _ feature.Store = featureStore{}

// evaluatedFlags evaluates a scope's flags once per request or job: Laravel
// checks features one at a time, and each evaluation is a /flags request.
var evaluatedFlags = laravel.OnceFor(func(ctx context.Context, scope string) (*posthog.FeatureFlagEvaluations, error) {
	distinctID := scopeDistinctID(scope)
	ctx = WithContext(ctx)
	requestContext, _ := posthog.RequestContextFromContext(ctx)
	if requestContext.DistinctId != distinctID {
		// Another identity doesn't take the request's visitor.
		requestContext = posthog.RequestContext{DistinctId: distinctID}
		ctx = posthog.WithFreshRequestContext(ctx, requestContext)
	}
	flags, err := From(ctx).EvaluateFlags(posthog.EvaluateFlagsPayload{
		DistinctId: distinctID,
		Groups:     groupsOf(requestContext),
	})
	if err != nil && !errors.Is(err, posthog.ErrSDKDisabled) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.WarnContext(ctx, "PostHog couldn't evaluate feature flags, so their own functions decide", "error", err)
	}
	return flags, nil
})

// scopeDistinctID returns the ID in a scope key, Kind|id. Laravel's guest and
// application-wide keys have no |.
func scopeDistinctID(scope string) string {
	_, id, _ := strings.Cut(scope, "|")
	return strings.TrimSpace(id)
}

// groupsOf returns the $groups of a request context, which are JSON in a job.
func groupsOf(requestContext posthog.RequestContext) posthog.Groups {
	switch groups := requestContext.Properties["$groups"].(type) {
	case posthog.Groups:
		return groups
	case map[string]any:
		decoded := posthog.NewGroups()
		for name, key := range groups {
			decoded.Set(name, fmt.Sprint(key))
		}
		return decoded
	}
	return nil
}

func (featureStore) Get(ctx context.Context, features, scopes []string) (map[feature.Pair][]byte, error) {
	evaluated := make([]*posthog.FeatureFlagEvaluations, len(scopes))
	slots := make(chan struct{}, maxConcurrentEvaluations)
	var wait sync.WaitGroup
	for i, scope := range scopes {
		if scopeDistinctID(scope) == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wait.Go(func() {
			defer func() { <-slots }()
			evaluated[i], _ = evaluatedFlags(ctx, scope)
		})
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	values := map[feature.Pair][]byte{}
	for i, scope := range scopes {
		if evaluated[i] == nil {
			continue
		}
		for _, name := range features {
			value := evaluated[i].GetFlag(name)
			if value == nil {
				continue
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			values[feature.Pair{Feature: name, Scope: scope}] = encoded
		}
	}
	return values, nil
}

func (featureStore) Add(context.Context, string, string, []byte) ([]byte, error) { return nil, nil }

func (featureStore) Set(ctx context.Context, name, _ string, _ []byte) error {
	warnReadOnly(ctx, "set", name)
	return nil
}

func (featureStore) UpdateAll(ctx context.Context, name string, _ []byte) error {
	warnReadOnly(ctx, "update", name)
	return nil
}

func (featureStore) Forget(ctx context.Context, name, _ string) error {
	warnReadOnly(ctx, "forget", name)
	return nil
}

func (featureStore) Purge(ctx context.Context, names ...string) error {
	for _, name := range names {
		warnReadOnly(ctx, "purge", name)
	}
	return nil
}

func (featureStore) Names(context.Context) ([]string, error) { return nil, nil }

func warnReadOnly(ctx context.Context, operation, name string) {
	slog.WarnContext(ctx, "PostHog feature flags are read-only in Laravel, so nothing changed. Change the flag in PostHog.", "operation", operation, "feature", name)
}
