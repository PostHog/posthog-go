package posthoglaravel_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	laravel "go.laravel.com"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/posthog/posthog-go/posthoglaravel/v2"
	"github.com/posthog/posthog-go/posthoglaravel/v2/posthoglaraveltest"
	"github.com/posthog/posthog-go/v2"
)

func TestAFailureThatEscapesIsUnhandled(t *testing.T) {
	client, events := newApp(t, nil)
	client.ActingAs(&User{ID: "42"}).Get("/fail/7").AssertInternalServerError()

	event := only(t, events.Captured("$exception"))
	require.Equal(t, "42", event.DistinctID)
	require.Equal(t, "laravel.reportable", event.Properties["$exception_source"])
	require.Equal(t, "error", event.Properties["$exception_level"])
	require.Equal(t, "/fail/{id}", event.Properties["$request_path"])
	entry, mechanism := exceptionOf(t, event)
	require.Equal(t, "posthoglaravel_test.paymentError", entry["type"])
	require.Equal(t, "stripe is down", entry["value"])
	require.Equal(t, "middleware", mechanism["type"])
	require.Equal(t, false, mechanism["handled"])
	require.Equal(t, false, mechanism["synthetic"])
	// Laravel only knows the line that called web.Fail.
	frames := framesOf(entry)
	require.Len(t, frames, 1)
	require.Contains(t, frames[0].(map[string]any)["filename"], "helpers_test.go")
}

func TestAPanicKeepsItsStack(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/panic").AssertInternalServerError()

	entry, mechanism := exceptionOf(t, only(t, events.Captured("$exception")))
	require.Equal(t, "panic", entry["type"])
	require.Equal(t, "the cart is gone", entry["value"])
	require.Equal(t, "panic", mechanism["type"])
	require.Equal(t, false, mechanism["handled"])
	frames := framesOf(entry)
	require.Greater(t, len(frames), 1)
	last := frames[len(frames)-1].(map[string]any)
	require.Contains(t, last["filename"], "helpers_test.go")
	require.Equal(t, true, last["in_app"])
	require.NotContains(t, last["function"], "0x")
	for _, frame := range frames {
		frame := frame.(map[string]any)
		if function := frame["function"].(string); strings.Contains(function, "laravel.com") || strings.HasPrefix(function, "net/http") {
			require.Equal(t, false, frame["in_app"], function)
			require.NotContains(t, function, "%2e")
		}
	}
}

func TestExpectedOutcomesArentCaptured(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/missing").AssertNotFound()
	client.Get("/no-such-route").AssertNotFound()
	events.AssertNothingCaptured()
}

func TestAReportedFailureIsHandledEvenBehindA500(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/report").AssertInternalServerError()

	_, mechanism := exceptionOf(t, only(t, events.Captured("$exception")))
	require.Equal(t, "generic", mechanism["type"])
	require.Equal(t, true, mechanism["handled"])
}

func TestAReportedFailureAndTheEscapedOneAreToldApart(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/report-then-fail").AssertInternalServerError()

	handled := map[any]any{}
	for _, event := range events.Captured("$exception") {
		entry, mechanism := exceptionOf(t, event)
		handled[entry["value"]] = mechanism["handled"]
	}
	require.Equal(t, map[any]any{"search is down": true, "stripe is down": false}, handled)
}

func TestATimeoutKeepsTheRoute(t *testing.T) {
	client, events := newApp(t, nil)
	client.ActingAs(&User{ID: "42"}).Get("/slow").AssertStatus(http.StatusServiceUnavailable)

	event := only(t, events.Captured("$exception"))
	require.Equal(t, "/slow", event.Properties["$request_path"])
	require.Equal(t, "42", event.DistinctID)
}

func TestFailuresOutsideARequestArePersonlessAndLeaveHandledOut(t *testing.T) {
	client, events := newApp(t, nil)
	laravel.Report(client.Context(), fmt.Errorf("indexing: %w", errors.Join(errPlain, &paymentError{"search"})))

	event := only(t, events.Captured("$exception"))
	require.NotEmpty(t, event.DistinctID)
	require.Equal(t, false, event.Options["process_person_profile"])
	list := event.Properties["$exception_list"].([]any)
	require.Len(t, list, 4)
	_, mechanism := exceptionOf(t, event)
	require.NotContains(t, mechanism, "handled")
	member := list[3].(map[string]any)
	require.Equal(t, "posthoglaravel_test.paymentError", member["type"])
	require.Equal(t, "member", member["mechanism"].(map[string]any)["source"])
	require.EqualValues(t, 1, member["mechanism"].(map[string]any)["parent_id"])
}

func TestExceptionCaptureCanBeTurnedOff(t *testing.T) {
	client, events := newApp(t, map[string]string{"POSTHOG_CAPTURE_EXCEPTIONS": "false"})
	client.Get("/fail/1").AssertInternalServerError()
	events.AssertNothingCaptured()
}

// nilCauseError wraps a typed nil pointer, whose Error method panics.
type nilCauseError struct{}

func (nilCauseError) Error() string { return "broken" }
func (nilCauseError) Unwrap() error { return (*paymentError)(nil) }

// uncomparableError panics when it's compared with ==.
type uncomparableError struct{ fields []string }

func (uncomparableError) Error() string { return "invalid" }

func TestUnusualErrorsDontBreakTheReport(t *testing.T) {
	client, events := newApp(t, nil)
	require.NotPanics(t, func() {
		laravel.Report(client.Context(), nilCauseError{})
		laravel.Report(client.Context(), fmt.Errorf("x: %w", uncomparableError{[]string{"a"}}))
	})
	require.Len(t, events.Captured("$exception"), 1)
}

func TestExceptionsCarryTheActiveSpan(t *testing.T) {
	client := laraveltest.New(t, options(), withEnv(nil), laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.TracerProvider = sdktrace.NewTracerProvider()
	}))
	events := posthoglaraveltest.New(t, client)
	client.WithHeader("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01").Get("/fail/1").AssertInternalServerError()

	event := only(t, events.Captured("$exception"))
	require.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", event.Properties["$trace_id"])
	require.Len(t, event.Properties["$span_id"], 16)
}

func TestAQueuedJobKeepsTheContextOfItsRequest(t *testing.T) {
	client, events, jobs := newQueueApp(t, map[string]string{"POSTHOG_CAPTURE_JOBS": "true"})
	client.ActingAs(&User{ID: "42"}).WithHeader("X-PostHog-Session-Id", "s-1").
		WithHeader("User-Agent", "browser/1").WithIP("203.0.113.9").Get("/dispatch").AssertOK()

	require.Len(t, jobs.payloads, 1)
	require.NotContains(t, string(jobs.payloads[0]), "203.0.113.9")
	require.NotContains(t, string(jobs.payloads[0]), "browser/1")
	work(client)

	shipped := only(t, events.Captured("order shipped"))
	require.Equal(t, "42", shipped.DistinctID)
	require.Equal(t, "s-1", shipped.Properties["$session_id"])
	require.Equal(t, "/dispatch", shipped.Properties["$request_path"])
	job := only(t, events.Captured("laravel_job"))
	require.Equal(t, "42", job.DistinctID)
	require.Equal(t, "success", job.Properties["outcome"])
	require.Contains(t, job.Properties["name"], "shipOrder")
	require.EqualValues(t, 1, job.Properties["attempts"])
}

func TestAJobThatFailsForGoodIsCapturedOnce(t *testing.T) {
	for _, test := range []struct{ fail, wantType, wantMechanism string }{
		{"error", "posthoglaravel_test.paymentError", "task"},
		{"missing", "web.Error", "task"},
		{"panic", "panic", "panic"},
	} {
		t.Run(test.fail, func(t *testing.T) {
			client, events, _ := newQueueApp(t, map[string]string{"POSTHOG_CAPTURE_JOBS": "true"})
			client.WithHeader("X-PostHog-Distinct-Id", "visitor").Get("/dispatch?fail=" + test.fail).AssertOK()
			work(client)

			event := only(t, events.Captured("$exception"))
			require.Equal(t, "visitor", event.DistinctID)
			require.Equal(t, "laravel.queue_job", event.Properties["$exception_source"])
			entry, mechanism := exceptionOf(t, event)
			require.Equal(t, test.wantType, entry["type"])
			require.Equal(t, test.wantMechanism, mechanism["type"])
			require.Equal(t, false, mechanism["handled"])
			require.Equal(t, "failed", only(t, events.Captured("laravel_job")).Properties["outcome"])

			// The same error reported later is another failure.
			laravel.Report(client.Context(), &paymentError{"stripe"})
			require.Len(t, events.Captured("$exception"), 2)
		})
	}
}

func TestAJobThatFailsInlineIsTheRequestsFailure(t *testing.T) {
	client, events := newApp(t, nil)
	client.Get("/dispatch?fail=error").AssertInternalServerError()

	event := only(t, events.Captured("$exception"))
	require.Equal(t, "laravel.reportable", event.Properties["$exception_source"])
}

func TestAnUnencodablePropertyDoesntStopAJobOrItsPersonlessOption(t *testing.T) {
	jobs := &memoryQueue{}
	client := laraveltest.New(t, options(), withQueue(jobs), withEnv(map[string]string{"QUEUE_CONNECTION": "memory", "POSTHOG_COOKIE_FALLBACK": "true"}))
	events := posthoglaraveltest.New(t, client)
	client.WithHeader("Cookie", "ph_phc_test_posthog="+jsCookie("anon-1", "anonymous", "s-1")).
		WithContext(func(ctx context.Context) context.Context {
			return withProperties(ctx, posthog.NewProperties().Set("bad", make(chan int)).Set("good", "kept"))
		}).Get("/dispatch").AssertOK()
	work(client)

	event := only(t, events.Captured("order shipped"))
	require.Equal(t, "anon-1", event.DistinctID)
	require.Equal(t, false, event.Options["process_person_profile"])
	require.Equal(t, "kept", event.Properties["good"])
}

func TestJobsCarryNoContextWhilePostHogIsDisabled(t *testing.T) {
	jobs := &memoryQueue{}
	client := laraveltest.New(t, options(), withQueue(jobs), withEnv(map[string]string{"QUEUE_CONNECTION": "memory", "POSTHOG_ENABLED": "false"}))
	client.ActingAs(&User{ID: "user-42"}).WithHeader("X-PostHog-Session-Id", "s-1").Get("/dispatch").AssertOK()

	require.Len(t, jobs.payloads, 1)
	require.NotContains(t, string(jobs.payloads[0]), "user-42")
	require.NotContains(t, string(jobs.payloads[0]), "s-1")
}

func TestDisablingTheClientAtRuntimeStopsCarryingContext(t *testing.T) {
	client, events, jobs := newQueueApp(t, nil)
	visitor := client.WithHeader("X-PostHog-Distinct-Id", "visitor")
	toggle := posthoglaravel.From(client.Context()).(posthog.Disabler)

	toggle.Disable()
	visitor.Get("/dispatch").AssertOK()
	visitor.Get("/fail/1").AssertInternalServerError()
	events.AssertNothingCaptured()
	toggle.Enable()
	visitor.Get("/dispatch").AssertOK()

	require.Len(t, jobs.payloads, 2)
	require.NotContains(t, string(jobs.payloads[0]), "visitor")
	require.Contains(t, string(jobs.payloads[1]), "visitor")
}

var errShared = errors.New("the database is gone")

type failShared struct{}

func (failShared) Handle(context.Context) error { return errShared }

type reportShared struct{}

func (reportShared) Handle(ctx context.Context) error {
	laravel.Report(withProperties(ctx, posthog.NewProperties().Set("reporter", "other job")), errShared)
	return nil
}

func TestAnotherJobsReportOfTheSameErrorIsItsOwnFailure(t *testing.T) {
	jobs := &memoryQueue{}
	client := laraveltest.New(t, options(), withQueue(jobs), withEnv(map[string]string{"QUEUE_CONNECTION": "memory"}),
		laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
			options.Jobs = []any{failShared{}, reportShared{}}
			// It runs between the capture of the failed job and Laravel's report.
			options.Listeners = []laravel.Listener{laravel.Listen(func(ctx context.Context, _ queue.JobFailed) error {
				queue.From(ctx).Attempt(ctx, reportShared{}, 1, "")
				return nil
			})}
		}))
	events := posthoglaraveltest.New(t, client)
	_, err := queue.Dispatch(client.Context(), failShared{})
	require.NoError(t, err)
	work(client)

	reporters := map[any]any{}
	for _, event := range events.Captured("$exception") {
		reporters[event.Properties["$exception_source"]] = event.Properties["reporter"]
	}
	require.Equal(t, map[any]any{"laravel.queue_job": nil, "laravel.reportable": "other job"}, reporters)
}
