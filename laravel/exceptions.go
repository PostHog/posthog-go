package posthoglaravel

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"sync"

	"go.laravel.com/queue"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/v2"
)

const (
	// sourceReportable and sourceJob are the $exception_source values of
	// PostHog's Laravel integration for PHP.
	sourceReportable = "laravel.reportable"
	sourceJob        = "laravel.queue_job"

	mechanismGeneric    = "generic"
	mechanismMiddleware = "middleware"
	mechanismPanic      = "panic"
	mechanismTask       = "task"

	maxPendingFailures = 32
)

// exceptionCapture captures the failures of one application.
type exceptionCapture struct {
	mu sync.Mutex
	// jobs are failures that jobFailed captured and Laravel is about to report
	// as well.
	jobs []error
}

// report is the web.Errors Report hook. During a request it holds the failure
// until the response shows whether it escaped the request's code.
func (c *exceptionCapture) report(ctx context.Context, err error) {
	defer recoverCapture(ctx)
	state := stateOf(ctx)
	// Laravel reports a failed job after its attempt, so a report from a request
	// or an attempt is another failure, even with an equal error.
	if state == nil && !inAttempt(ctx) && c.takeJob(err) {
		return
	}
	if !serviceOf(ctx).Sends() {
		return
	}

	mechanism := &posthog.ExceptionMechanism{Type: mechanismGeneric}
	var location string
	if state != nil {
		ctx = state.failureContext(ctx)
		location = state.failures.takeLocation(err)
		mechanism.Handled = posthog.Ptr(true)
	}
	failure := &pendingFailure{ctx: withAnyContext(ctx), err: err, exception: newException(err, mechanism, sourceReportable, location)}
	if state == nil {
		// Laravel reports a command that failed and an error that a command
		// reported itself alike, so whether it was handled is unknown.
		failure.send()
		return
	}
	state.failures.add(failure)
}

// respond is the web.Errors Respond hook. Laravel calls it with the error that
// a 5xx response renders, which escaped the request's code.
func (c *exceptionCapture) respond(r *web.Request, res *web.Response, err error) *web.Response {
	defer recoverCapture(r)
	if state := stateOf(r); state != nil && res.Status >= 500 {
		state.failures.rendered(err)
	}
	return nil
}

// jobFailed captures a job that failed for good on a worker. Laravel reports
// the same error right after.
func (c *exceptionCapture) jobFailed(ctx context.Context, failed queue.JobFailed) error {
	defer recoverCapture(ctx)
	if isFault(failed.Err) {
		c.mu.Lock()
		if len(c.jobs) >= maxPendingFailures {
			c.jobs = slices.Delete(c.jobs, 0, 1)
		}
		c.jobs = append(c.jobs, failed.Err)
		c.mu.Unlock()
	}
	if !serviceOf(ctx).Sends() {
		return nil
	}
	mechanism := &posthog.ExceptionMechanism{Type: mechanismTask, Handled: posthog.Ptr(false)}
	exception := newException(failed.Err, mechanism, sourceJob, "")
	_ = From(withAnyContext(ctx)).Enqueue(exception)
	return nil
}

// inAttempt reports whether ctx belongs to a running job, which only
// queue.AttemptOf's panic tells.
func inAttempt(ctx context.Context) (running bool) {
	defer func() { running = recover() == nil }()
	queue.AttemptOf(ctx)
	return true
}

func (c *exceptionCapture) takeJob(err error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.jobs, func(job error) bool { return sameError(job, err) })
	if i < 0 {
		return false
	}
	c.jobs = slices.Delete(c.jobs, i, i+1)
	return true
}

// recoverCapture keeps a panic in an application's Error or Unwrap method from
// breaking Laravel's own error handling.
func recoverCapture(ctx context.Context) {
	if value := recover(); value != nil {
		slog.WarnContext(ctx, "PostHog could not capture a failure", "panic", value)
	}
}

// isFault reports whether Laravel reports err: it doesn't report client errors
// or a status that code chose without a cause.
func isFault(err error) bool {
	if chosen, ok := errors.AsType[*web.Error](err); ok && chosen.Err == nil {
		return false
	}
	return web.StatusOf(err) >= 500
}

// sameError reports whether a and b are one error value, without the panic of
// comparing types that can't be compared.
func sameError(a, b error) bool {
	if a == nil || b == nil || reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	if !reflect.ValueOf(a).Comparable() || !reflect.ValueOf(b).Comparable() {
		return a.Error() == b.Error()
	}
	return a == b
}

type pendingFailure struct {
	ctx       context.Context
	err       error
	exception posthog.Exception
}

func (f *pendingFailure) send() {
	_ = From(f.ctx).Enqueue(f.exception)
}

// pendingFailures are the failures reported during a request before its
// response. The zero value is open.
type pendingFailures struct {
	mu      sync.Mutex
	closed  bool
	waiting []*pendingFailure
	// logged is the message and location of the last failure Laravel logged,
	// which it reports next.
	loggedMessage, loggedLocation string
}

func (p *pendingFailures) add(failure *pendingFailure) {
	p.mu.Lock()
	send := failure
	if !p.closed {
		send = nil
		if len(p.waiting) >= maxPendingFailures {
			send, p.waiting = p.waiting[0], slices.Delete(p.waiting, 0, 1)
		}
		p.waiting = append(p.waiting, failure)
	}
	p.mu.Unlock()
	if send != nil {
		send.send()
	}
}

// rendered sends the failure that a 5xx response rendered as unhandled.
func (p *pendingFailures) rendered(err error) {
	p.mu.Lock()
	var failure *pendingFailure
	for i, waiting := range slices.Backward(p.waiting) {
		if sameError(waiting.err, err) {
			failure, p.waiting = waiting, slices.Delete(p.waiting, i, i+1)
			break
		}
	}
	p.mu.Unlock()
	if failure == nil {
		return
	}
	mechanism := failure.exception.ExceptionList[0].Mechanism
	mechanism.Handled = posthog.Ptr(false)
	if mechanism.Type == mechanismGeneric {
		mechanism.Type = mechanismMiddleware
	}
	failure.send()
}

// close sends the failures that no response rendered, which the request's code
// reported and carried on from. Later ones, such as from background work, are
// sent at once.
func (p *pendingFailures) close() {
	p.mu.Lock()
	waiting := p.waiting
	p.waiting, p.closed = nil, true
	p.mu.Unlock()
	for _, failure := range waiting {
		failure.send()
	}
}

func (p *pendingFailures) logLocation(message, location string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loggedMessage, p.loggedLocation = message, location
}

func (p *pendingFailures) takeLocation(err error) string {
	message := err.Error()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loggedMessage != message {
		return ""
	}
	location := p.loggedLocation
	p.loggedMessage, p.loggedLocation = "", ""
	return location
}

// failureContext returns ctx, or the request's latest context when the failure
// was reported outside the middleware that set the route, such as a timeout's.
func (s *requestState) failureContext(ctx context.Context) context.Context {
	requestContext, _ := posthog.RequestContextFromContext(ctx)
	s.mu.Lock()
	outside := s.route != "" && requestContext.Properties["$request_path"] == nil
	s.mu.Unlock()
	if outside {
		return s.context(ctx)
	}
	return ctx
}

// locationHandler reads the location that Laravel logs with a failure, the
// line that called web.Fail. The Report hook that runs next doesn't get it.
type locationHandler struct {
	next slog.Handler
}

func (h locationHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level) || (level >= slog.LevelError && stateOf(ctx) != nil)
}

func (h locationHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		if state := stateOf(ctx); state != nil {
			for attr := range record.Attrs {
				if attr.Key == "location" {
					state.failures.logLocation(record.Message, attr.Value.String())
				}
			}
		}
	}
	if !h.next.Enabled(ctx, record.Level) {
		return nil
	}
	return h.next.Handle(ctx, record)
}

func (h locationHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return locationHandler{h.next.WithAttrs(attrs)}
}

func (h locationHandler) WithGroup(name string) slog.Handler {
	return locationHandler{h.next.WithGroup(name)}
}
