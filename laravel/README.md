# PostHog for Laravel for Go

This module adds PostHog to [Laravel for Go](https://laravel.com/go) applications. It runs each request with a PostHog request context, captures the failures Laravel reports, reads Laravel's features from PostHog feature flags, and flushes events on shutdown.

It needs Go 1.27 and Laravel for Go v0.7.0 or later. Laravel for Go is in 0.x and this module's API is made of its types, so a minor release may change that API or require a newer Laravel.

## Installation

```bash
go get github.com/posthog/posthog-go/laravel/v2
```

The package is named `posthoglaravel`, so it doesn't clash with Laravel's own `laravel`.

List the package in `bootstrap/app.go`, and append `IdentifyUser` after `auth.Session`:

```go
return laravel.Options{
	Packages: []laravel.Package{posthoglaravel.New()},
	Middleware: func(m *laravel.Middleware, cfg *config.Config) {
		m.Web.Append(auth.Session[models.User]{}, posthoglaravel.IdentifyUser{})
	},
	// ...
}
```

Set the project token in `.env`:

```ini
POSTHOG_PROJECT_TOKEN=phc_...
POSTHOG_HOST=https://us.i.posthog.com
```

Run `laravel posthog:doctor` to check the configuration without a network request, and `laravel posthog:test --send` to send one test event.

## Configuration

| Variable | Default | Effect |
| --- | --- | --- |
| `POSTHOG_PROJECT_TOKEN` | none | The project token. Without one, the client is disabled. |
| `POSTHOG_HOST` | US Cloud | The ingestion host. |
| `POSTHOG_ENABLED` | `true` | `false` disables the client. |
| `POSTHOG_TRACING_HEADERS` | `true` | Whether to read `X-PostHog-Distinct-Id` and `X-PostHog-Session-Id`. |
| `POSTHOG_COOKIE_FALLBACK` | `false` | Whether to read the posthog-js cookie when a request has neither tracing header. |
| `POSTHOG_SESSION_IDLE_TIMEOUT` | `1800` | Seconds a cookie session may be idle, clamped to 60 through 36000. |
| `POSTHOG_CAPTURE_IP` | `true` | Whether to add the request's `$ip`. |
| `POSTHOG_CAPTURE_EXCEPTIONS` | `true` | Whether to capture the failures Laravel reports. |
| `POSTHOG_CAPTURE_REQUESTS` | `false` | Whether to capture a `laravel_request` event per matched request. |
| `POSTHOG_CAPTURE_JOBS` | `false` | Whether to capture a `laravel_job` event per finished queued job. |

Functions given to `New` change these settings in code. They can also set groups, and any other setting of the PostHog client:

```go
posthoglaravel.New(func(cfg *posthoglaravel.Config) {
	cfg.Groups = func(r *web.Request) posthog.Groups {
		return posthog.NewGroups().Set("company", tenant(r))
	}
	cfg.Client.SuperProperties = posthog.NewProperties().Set("service", "shop")
})
```

## Capturing events

`posthoglaravel.From` returns the client bound to the context you pass, so events take the request's identity, session, and metadata:

```go
func Store(r *web.Request) *web.Response {
	_ = posthoglaravel.From(r).Enqueue(posthog.Capture{Event: "checkout completed"})

	return web.RedirectRoute("checkout.thanks")
}
```

Don't fail a request or a job with the error `Enqueue` returns: it is `posthog.ErrSDKDisabled` wherever PostHog is disabled or has no project token, such as in development.

Call `From` where you use the client instead of keeping it across requests. The request context has:

- the identity and session of the tracing headers, which are analytics context and never proof of who the user is;
- `$request_method`, and for routes in the web and API groups, `$request_path` set to the route's pattern, such as `/users/{user}`. Other requests have no `$request_path`, and `$current_url` is never sent, so paths don't carry IDs or tokens;
- `$ip`, which follows the application's trusted proxies, `$user_agent`, and `$raw_user_agent`;
- the groups that `Config.Groups` returns.

`IdentifyUser` makes the logged-in user's `AuthIdentifier` the distinct ID, in place of the header's. A guest keeps the header's identity. Without any identity, events are personless.

The Go SDK turns GeoIP off by default, so `$ip` doesn't add a location. Set `cfg.Client.DisableGeoIP = posthog.Ptr(false)` to turn it on. `POSTHOG_CAPTURE_IP=false` only stops the SDK from sending the visitor's address: PostHog still sees the address of your server. IP addresses can be personal data.

With `POSTHOG_COOKIE_FALLBACK=true`, a request with neither tracing header takes its identity and live session from the project's posthog-js cookie. It skips visitors whose `__ph_opt_in_out_<token>` cookie opts out, and events for an anonymous visitor are personless. It's off by default because the server can't see an opt-out that posthog-js keeps in local storage.

### Jobs and background work

Queued jobs use the context of the request that dispatched them, and so do `r.Background` and streamed responses:

```go
func (j ShipOrder) Handle(ctx context.Context) error {
	// Ship the order...

	_ = posthoglaravel.From(ctx).Enqueue(posthog.Capture{Event: "order shipped"})

	return nil
}
```

Laravel stores the context in the job's payload, so it leaves out `$ip`, `$user_agent`, and `$raw_user_agent`. Code that reads `posthog.RequestContextFromContext` itself in a job should call `posthoglaravel.WithContext(ctx)` first.

## Exceptions

The failures Laravel reports, the errors and panics with a `5xx` status, become `$exception` events with the request context. Laravel still logs and renders them. Errors with a client status, such as a `404`, and errors that `Errors.Ignore` ignores aren't captured.

| Failure | `$exception_source` | Mechanism | `handled` |
| --- | --- | --- | --- |
| Rendered as the `5xx` response | `laravel.reportable` | `middleware`, or `panic` | `false` |
| Reported with `r.Report` in a request, or by its background work | `laravel.reportable` | `generic`, or `panic` | `true` |
| Reported outside a request, such as in a command | `laravel.reportable` | `generic`, or `panic` | left out, as Laravel doesn't tell |
| A job that failed for good on a worker | `laravel.queue_job` | `task`, or `panic` | `false` |

A Go error has no stack. An error passed to `web.Fail` has the one frame that Laravel logs as its `location`, and a panic has its full stack. A failed job is captured once, even when Laravel doesn't report it because of its status. A job on the `sync` connection runs inline, so its error reaches the code that dispatched it.

When Laravel exports OpenTelemetry traces, exceptions carry the `$trace_id` and `$span_id` of the active span.

## Feature flags

With `FEATURE_STORE=posthog`, Laravel's features read PostHog feature flags. A scope's flags are evaluated for the ID in its key, so a user's `FeatureScope` should use their `AuthIdentifier`:

```go
func (u *User) FeatureScope() string { return feature.KeyOf("User", u.ID) }
```

A team and a user with the same ID are the same PostHog person, so give other scopes IDs no user has, such as `team-42`. The request's groups are sent with the flags of the request's own identity.

A boolean flag is the feature's `bool`, and a multivariate flag's variant is a string. Each scope's flags are evaluated once per request or job. A flag PostHog doesn't return, and every guest or application-wide feature, falls back to the feature's own function. So does every flag when PostHog can't be reached, with a warning in the log.

PostHog's flags are read-only here: activating, forgetting, or purging a feature logs a warning and changes nothing. Laravel for Go only checks features that the application defines. For others, use `posthoglaravel.From(ctx).EvaluateFlags`.

## Server events

| Event | Properties |
| --- | --- |
| `laravel_request` | `route` (the matched pattern), `method`, `status_code`, `duration_ms` |
| `laravel_job` | `name`, `outcome` (`success` or `failed`), `attempts`, `duration_ms` |

Only routes in the web and API groups, and jobs run by a worker, are captured.

## Delivery

The client sends queued events every 5 seconds or once 100 are queued. The package flushes them when the server or a queue worker stops, after the requests or jobs in progress finish. Other console commands don't run Laravel's ticks, so a command that captures events should call `posthoglaravel.From(ctx).FlushWithContext(ctx)` before it returns.

## Testing

`posthoglaraveltest` records the events an application captures in place of sending them:

```go
func TestCheckoutIsCaptured(t *testing.T) {
	client := tests.New(t)
	events := posthoglaraveltest.New(t, client)

	client.Post("/checkout", form)

	events.AssertCaptured("checkout completed")
}
```

`Events` and `Captured` return what each event would send. Feature flags evaluate as missing.

## Compatibility and development

See [example/main.go](example/main.go) for an application to try locally. This is a separate Go module so that the core `posthog-go` module doesn't depend on Laravel. Its `go.mod` replaces `posthog-go` with its directory in this repository. Run its checks from this directory:

```bash
go build ./... && go vet ./... && go test -race -count=1 -timeout=5m ./...
```
