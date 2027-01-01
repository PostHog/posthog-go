package posthoglaravel

import (
	"context"
	"time"

	"go.laravel.com/queue"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/v2"
)

// The opt-in server events have the names and properties of PostHog's Laravel
// integration for PHP.

// captureRequest captures the laravel_request event of a matched request, as
// the user that IdentifyUser found.
func (s *requestState) captureRequest(r *web.Request, res *web.Response, duration time.Duration) {
	s.mu.Lock()
	route := s.route
	s.mu.Unlock()
	if route == "" || !serviceOf(r).Sends() {
		return
	}
	status := res.Status
	if status == 0 {
		status = 200
	}
	_ = From(s.context(r)).Enqueue(posthog.Capture{
		Event: "laravel_request",
		Properties: posthog.NewProperties().
			Set("route", route).
			Set("method", r.Method).
			Set("status_code", status).
			Set("duration_ms", milli(duration)),
	})
}

// captureJob captures the laravel_job event of an attempt that ended its job.
func captureJob(ctx context.Context, processed queue.JobProcessed) error {
	var outcome string
	switch processed.Outcome {
	case queue.Succeeded:
		outcome = "success"
	case queue.Failed:
		outcome = "failed"
	default:
		return nil
	}
	if !serviceOf(ctx).Sends() {
		return nil
	}
	_ = From(withAnyContext(ctx)).Enqueue(posthog.Capture{
		Event: "laravel_job",
		Properties: posthog.NewProperties().
			Set("name", processed.Job.Name).
			Set("outcome", outcome).
			Set("attempts", processed.Job.Attempt).
			Set("duration_ms", milli(processed.Duration)),
	})
	return nil
}

func milli(duration time.Duration) float64 {
	return float64(duration.Microseconds()) / 1000
}
