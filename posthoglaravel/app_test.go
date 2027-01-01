package posthoglaravel_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/posthoglaravel/v2"
	"github.com/posthog/posthog-go/v2"
)

func withProperties(ctx context.Context, properties posthog.Properties) context.Context {
	return posthog.WithRequestContext(ctx, posthog.RequestContext{Properties: properties})
}

var (
	newCheckout = feature.Define("new-checkout", func(context.Context, *User) (bool, error) { return false, nil })
	buttonColor = feature.Define("button-color", func(context.Context, *User) (string, error) { return "blue", nil })
	localOnly   = feature.Define("local-only", func(context.Context, *User) (bool, error) { return true, nil })
	banner      = feature.Define("banner", func(context.Context, feature.Global) (bool, error) { return true, nil })
)

const twoFlags = `{"flags":{
	"new-checkout":{"key":"new-checkout","enabled":true},
	"button-color":{"key":"button-color","enabled":true,"variant":"seafoam-green"}}}`

func newFlagsApp(t *testing.T, server *fakePostHog, change ...func(*posthoglaravel.Config)) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, options(change...), withEnv(map[string]string{"POSTHOG_HOST": server.URL, "FEATURE_STORE": "posthog"}),
		laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
			options.Features = []feature.Definition{newCheckout, buttonColor, localOnly, banner}
		}))
}

func TestTheFeatureStoreReadsPostHogFlagsOncePerUnitOfWork(t *testing.T) {
	server := newFakePostHog(t)
	server.answer = func(body map[string]any) (int, string) {
		if body["distinct_id"] == "42" {
			return http.StatusOK, twoFlags
		}
		return http.StatusInternalServerError, ""
	}
	client := newFlagsApp(t, server)
	ctx := client.Context()

	active, err := feature.For(&User{ID: "42"}).Active(ctx, newCheckout)
	require.NoError(t, err)
	require.True(t, active)
	color, err := feature.For(&User{ID: "42"}).Value(ctx, buttonColor)
	require.NoError(t, err)
	require.Equal(t, "seafoam-green", color)
	active, err = feature.For(&User{ID: "42"}).Active(ctx, localOnly)
	require.NoError(t, err)
	require.True(t, active, "a flag PostHog doesn't return falls back to its function")
	active, err = feature.Active(ctx, banner)
	require.NoError(t, err)
	require.True(t, active, "an application-wide feature has no PostHog identity")
	require.Len(t, server.evaluations(), 1)

	color, err = feature.For(&User{ID: "7"}).Value(ctx, buttonColor)
	require.NoError(t, err, "a PostHog outage doesn't fail the check")
	require.Equal(t, "blue", color)
	require.NoError(t, feature.For(&User{ID: "42"}).Activate(ctx, localOnly), "a write only warns")

	require.NoError(t, client.Tick("posthog:flush"))
	called := map[any]any{}
	for _, event := range server.named("$feature_flag_called") {
		if event["distinct_id"] == "42" {
			properties := event["properties"].(map[string]any)
			called[properties["$feature_flag"]] = properties["$feature_flag_response"]
		}
	}
	require.Equal(t, true, called["new-checkout"])
	require.Equal(t, "seafoam-green", called["button-color"])
}

func TestACanceledFlagCheckFailsInsteadOfFallingBack(t *testing.T) {
	server := newFakePostHog(t)
	ctx, cancel := context.WithCancel(newFlagsApp(t, server).Context())
	cancel()
	_, err := feature.For(&User{ID: "42"}).Active(ctx, newCheckout)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, server.evaluations())
}

func TestLoadEvaluatesEveryScope(t *testing.T) {
	server := newFakePostHog(t)
	server.answer = func(map[string]any) (int, string) { return http.StatusOK, twoFlags }
	client := newFlagsApp(t, server)
	ctx := client.Context()

	var all []*User
	for i := range 20 {
		all = append(all, &User{ID: fmt.Sprint(i)})
	}
	require.NoError(t, feature.Load(ctx, newCheckout, all...))
	active, err := feature.For(all[19]).Active(ctx, newCheckout)
	require.NoError(t, err)
	require.True(t, active)
	require.Len(t, server.evaluations(), 20)
}

func TestFlagsUseTheRequestsGroupsOnlyForItsOwnIdentity(t *testing.T) {
	server := newFakePostHog(t)
	server.answer = func(map[string]any) (int, string) { return http.StatusOK, twoFlags }
	client := laraveltest.New(t, options(func(cfg *posthoglaravel.Config) {
		cfg.Groups = func(*web.Request) posthog.Groups { return posthog.NewGroups().Set("company", "acme") }
	}), withEnv(map[string]string{"POSTHOG_HOST": server.URL, "FEATURE_STORE": "posthog"}),
		laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
			options.Features = []feature.Definition{newCheckout}
			options.Errors.Render = func(r *web.Request, err error) *web.Response {
				for _, id := range []string{"42", "7"} {
					if _, err := feature.For(&User{ID: id}).Active(r, newCheckout); err != nil {
						return nil
					}
				}
				return web.Text("ok")
			}
		}))
	client.ActingAs(&User{ID: "42"}).Get("/missing").AssertOK()

	groups := map[any]any{}
	for _, body := range server.evaluations() {
		groups[body["distinct_id"]] = body["groups"]
	}
	require.Equal(t, map[string]any{"company": "acme"}, groups["42"])
	require.Empty(t, groups["7"])
}

func TestTheFlushTickSendsQueuedEvents(t *testing.T) {
	server := newFakePostHog(t)
	client := laraveltest.New(t, options(), withEnv(map[string]string{"POSTHOG_HOST": server.URL}))
	require.NoError(t, client.Tick("posthog:flush"), "a client nothing used has nothing to flush")
	client.WithHeader("X-PostHog-Distinct-Id", "visitor").Get("/work").AssertOK()
	require.NoError(t, client.Tick("posthog:flush"))

	events := server.named("work completed")
	require.Len(t, events, 1)
	require.Equal(t, "visitor", events[0]["distinct_id"])
}

func TestWithoutATokenNothingIsSent(t *testing.T) {
	server := newFakePostHog(t)
	for _, env := range []map[string]string{{"POSTHOG_PROJECT_TOKEN": ""}, {"POSTHOG_ENABLED": "false"}} {
		all := map[string]string{"POSTHOG_HOST": server.URL, "POSTHOG_CAPTURE_REQUESTS": "true"}
		maps.Copy(all, env)
		client := laraveltest.New(t, options(), withEnv(all))
		client.Get("/work").AssertOK()
		client.Get("/fail/1").AssertInternalServerError()
		require.NoError(t, client.Tick("posthog:flush"))
	}
	require.Empty(t, server.events)
}

func TestDoctorChecksTheConfiguration(t *testing.T) {
	server := newFakePostHog(t)
	for _, test := range []struct {
		env    map[string]string
		code   int
		output string
	}{
		{map[string]string{"POSTHOG_HOST": server.URL}, 0, "PostHog is configured"},
		{map[string]string{"POSTHOG_PROJECT_TOKEN": ""}, 1, "isn't set"},
		{map[string]string{"POSTHOG_PROJECT_TOKEN": "phx_secret"}, 1, "personal API key"},
		{map[string]string{"POSTHOG_HOST": "us.i.posthog.com"}, 1, "HTTP or HTTPS"},
	} {
		client := laraveltest.New(t, options(), withEnv(test.env))
		result := client.Command("posthog:doctor")
		result.AssertExitCode(test.code)
		result.AssertErrorOutputContains(test.output)
	}
	require.Empty(t, server.events)
}

func TestTheTestCommandSendsOneEventOnlyWhenAsked(t *testing.T) {
	server := newFakePostHog(t)
	client := laraveltest.New(t, options(), withEnv(map[string]string{"POSTHOG_HOST": server.URL}))
	client.Command("posthog:test").AssertExitCode(1)
	require.Empty(t, server.events)

	client.Command("posthog:test --send").AssertSuccessful()
	sent := server.named("posthog test event")
	require.Len(t, sent, 1)
	require.True(t, strings.HasPrefix(sent[0]["distinct_id"].(string), "posthog-test-"))

	server.Close()
	client.Command("posthog:test --send").AssertExitCode(1)
}

func TestAnInvalidClientStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{posthoglaravel.New(func(cfg *posthoglaravel.Config) {
			cfg.Client.BatchSize = -1
		})},
	})
	require.ErrorContains(t, err, "BatchSize")
}

func TestTheFakeKeepsTheClientsSettings(t *testing.T) {
	client, events := newApp(t, map[string]string{"POSTHOG_ENABLED": "false"}, func(cfg *posthoglaravel.Config) {
		cfg.Client.SuperProperties = posthog.NewProperties().Set("app", "shop")
		cfg.Client.BeforeSend = func(msg posthog.Message) posthog.Message {
			if event, ok := msg.(posthog.Capture); ok && event.Event == "profile viewed" {
				return nil
			}
			return msg
		}
	})
	client.Get("/work").AssertOK()
	client.Get("/users/1").AssertOK()
	ctx := client.Context()
	require.NoError(t, posthoglaravel.From(ctx).EnqueueAI(posthog.Capture{DistinctId: "u", Event: "$ai_generation"}))

	events.AssertCaptured("work completed")
	events.AssertNotCaptured("profile viewed")
	events.AssertCaptured("$ai_generation")
	require.Equal(t, "shop", events.Events()[0].Properties["app"])
}
