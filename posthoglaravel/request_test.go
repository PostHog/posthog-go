package posthoglaravel_test

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/posthoglaravel/v2"
	"github.com/posthog/posthog-go/v2"
)

func TestCapturesTakeTheTracingHeadersAndRequestMetadata(t *testing.T) {
	client, events := newApp(t, nil)
	client.WithHeader("X-PostHog-Distinct-Id", "visitor").
		WithHeader("X-PostHog-Session-Id", "session-1").
		WithHeader("User-Agent", "browser/1").
		WithIP("203.0.113.9").
		Get("/users/42?secret=1").AssertOK()

	event := only(t, events.Captured("profile viewed"))
	require.Equal(t, "visitor", event.DistinctID)
	require.Equal(t, "session-1", event.Properties["$session_id"])
	require.Equal(t, "GET", event.Properties["$request_method"])
	require.Equal(t, "/users/{user}", event.Properties["$request_path"])
	require.Equal(t, "browser/1", event.Properties["$user_agent"])
	require.Equal(t, "browser/1", event.Properties["$raw_user_agent"])
	require.Equal(t, "203.0.113.9", event.Properties["$ip"])
	require.NotContains(t, event.Properties, "$current_url")
}

func TestAPIRoutesHaveTheirPatternAndBareRoutesKeepTheirPathOut(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/api/orders/7").AssertOK()
	client.Get("/hooks/secret-token").AssertOK()

	require.Equal(t, "/api/orders/{order}", only(t, events.Captured("order viewed")).Properties["$request_path"])
	require.NotContains(t, only(t, events.Captured("hook received")).Properties, "$request_path")
	require.NotContains(t, fmt.Sprint(events.Events()), "secret-token")
}

func TestTheLoggedInUserWinsOverTheHeader(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/login/42").AssertOK()
	client.WithHeader("X-PostHog-Distinct-Id", "visitor").Get("/work").AssertOK()

	require.Equal(t, "42", only(t, events.Captured("work completed")).DistinctID)
}

func TestARequestWithoutAnIdentityIsPersonless(t *testing.T) {
	client, events := newApp(t, map[string]string{"POSTHOG_TRACING_HEADERS": "false", "POSTHOG_CAPTURE_IP": "false"})
	client.WithHeader("X-PostHog-Distinct-Id", "visitor").Get("/work").AssertOK()

	event := only(t, events.Captured("work completed"))
	require.NotEqual(t, "visitor", event.DistinctID)
	require.NotEmpty(t, event.DistinctID)
	require.Equal(t, false, event.Options["process_person_profile"])
	require.NotContains(t, event.Properties, "$ip")
}

func TestAnOuterContextWinsExceptForTheRawPathAndIP(t *testing.T) {
	client, events := newApp(t, map[string]string{"POSTHOG_CAPTURE_IP": "false"})
	client.WithHeader("X-PostHog-Distinct-Id", "visitor").WithContext(func(ctx context.Context) context.Context {
		return posthog.WithRequestContext(ctx, posthog.RequestContext{DistinctId: "outer", Properties: posthog.NewProperties().
			Set("$current_url", "https://shop.test/hooks/secret").Set("$request_path", "/hooks/secret").
			Set("$ip", "203.0.113.9").Set("tenant", "acme")})
	}).Get("/hooks/secret").AssertOK()

	event := only(t, events.Captured("hook received"))
	require.Equal(t, "outer", event.DistinctID)
	require.Equal(t, "acme", event.Properties["tenant"])
	for _, key := range []string{"$current_url", "$request_path", "$ip"} {
		require.NotContains(t, event.Properties, key)
	}
}

func TestTheGroupResolverAddsGroups(t *testing.T) {
	client, events := newApp(t, nil, func(cfg *posthoglaravel.Config) {
		cfg.Groups = func(r *web.Request) posthog.Groups {
			return posthog.NewGroups().Set("company", r.Header.Get("X-Company"))
		}
	})
	client.WithHeader("X-Company", "acme").Get("/work").AssertOK()

	require.Equal(t, map[string]any{"company": "acme"}, only(t, events.Captured("work completed")).Properties["$groups"])
}

func jsCookie(id, state, session string) string {
	now := time.Now().UnixMilli()
	return url.PathEscape(fmt.Sprintf(`{"distinct_id":%q,"$user_state":%q,"$sesid":[%d,%q,%d]}`, id, state, now, session, now))
}

func TestTheCookieFallbackIsOffByDefault(t *testing.T) {
	client, events := newApp(t, nil)
	client.WithHeader("Cookie", "ph_phc_test_posthog="+jsCookie("anon-1", "anonymous", "s-1")).Get("/api/orders/1").AssertOK()

	event := only(t, events.Captured("order viewed"))
	require.NotEqual(t, "anon-1", event.DistinctID)
	require.NotContains(t, event.Properties, "$session_id")
}

func TestTheCookieFallbackLinksVisitors(t *testing.T) {
	cookie := "ph_phc_test_posthog="
	for _, test := range []struct {
		name, cookie, header string
		wantID, wantSession  any
		wantOption           any
	}{
		{"anonymous", cookie + jsCookie("anon%2F1", "anonymous", "s-1"), "", "anon%2F1", "s-1", false},
		{"identified", cookie + jsCookie("user-1", "identified", "s-1"), "", "user-1", "s-1", nil},
		{"header wins", cookie + jsCookie("anon-1", "anonymous", "s-1"), "visitor", "visitor", nil, nil},
		{"opted out", "__ph_opt_in_out_phc_test=0; " + cookie + jsCookie("anon-1", "anonymous", "s-1"), "", nil, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, events := newApp(t, map[string]string{"POSTHOG_COOKIE_FALLBACK": "true"})
			request := client.WithHeader("Cookie", test.cookie)
			if test.header != "" {
				request = request.WithHeader("X-PostHog-Distinct-Id", test.header)
			}
			request.Get("/api/orders/1").AssertOK()

			event := only(t, events.Captured("order viewed"))
			if test.wantID != nil {
				require.Equal(t, test.wantID, event.DistinctID)
			} else {
				require.NotEqual(t, "anon-1", event.DistinctID)
			}
			require.Equal(t, test.wantSession, event.Properties["$session_id"])
			require.Equal(t, test.wantOption, event.Options["process_person_profile"])
		})
	}
}

func TestOnlyTheAnonymousVisitorIsPersonless(t *testing.T) {
	client, events := newApp(t, map[string]string{"POSTHOG_COOKIE_FALLBACK": "true"})
	visitor := client.WithHeader("Cookie", "ph_phc_test_posthog="+jsCookie("anon-1", "anonymous", "s-1"))
	visitor.Get("/other-user").AssertOK()
	visitor.ActingAs(&User{ID: "42"}).Get("/work").AssertOK()

	require.NotContains(t, only(t, events.Captured("invited")).Options, "process_person_profile")
	require.Equal(t, false, only(t, events.Captured("inviting")).Options["process_person_profile"])
	identified := only(t, events.Captured("work completed"))
	require.Equal(t, "42", identified.DistinctID)
	require.NotContains(t, identified.Options, "process_person_profile")
}

func TestRequestEventsAreOptInAndNameTheLoggedInUser(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/work").AssertOK()
	events.AssertNotCaptured("laravel_request")

	client, events = newApp(t, map[string]string{"POSTHOG_CAPTURE_REQUESTS": "true"})
	client.ActingAs(&User{ID: "42"}).Get("/users/7").AssertOK()
	client.Get("/fail/7").AssertInternalServerError()
	client.Get("/hooks/secret-token").AssertOK()

	captured := events.Captured("laravel_request")
	require.Len(t, captured, 2)
	require.Equal(t, "42", captured[0].DistinctID)
	require.Equal(t, "/users/{user}", captured[0].Properties["route"])
	require.Equal(t, "GET", captured[0].Properties["method"])
	require.EqualValues(t, 200, captured[0].Properties["status_code"])
	require.IsType(t, float64(0), captured[0].Properties["duration_ms"])
	require.EqualValues(t, 500, captured[1].Properties["status_code"])
}

func TestBackgroundWorkAndStreamsKeepTheRequestContext(t *testing.T) {
	client, events := newApp(t, nil)
	visitor := client.WithHeader("X-PostHog-Distinct-Id", "visitor")
	visitor.Get("/background").AssertOK()
	visitor.Get("/stream").AssertOK()

	for _, name := range []string{"background work", "streamed", "$exception"} {
		require.Equal(t, "visitor", only(t, events.Captured(name)).DistinctID, name)
	}
}
