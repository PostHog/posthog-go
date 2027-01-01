# Getting started

The Go SDK runs on your server and requires Go 1.24 or later.

Create one client with the project token and host from your [project settings](https://app.posthog.com/project/settings). Call `Enqueue` with a `Capture` to send your first event.

The client queues events and sends them in batches, so call `Close` before your program exits. If you don't, the last events are lost.

## Install

```bash
go get github.com/posthog/posthog-go/v2
```

## Initialize and capture

Create one client for your server's lifetime, check the error from `NewWithConfig`, and close it on exit. Use `https://eu.i.posthog.com` for EU Cloud.

```go
package main

import (
	"log"

	"github.com/posthog/posthog-go/v2"
)

func main() {
	client, err := posthog.NewWithConfig("<ph_project_api_key>", posthog.Config{
		Endpoint: "https://us.i.posthog.com",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close() // flushes queued events

	client.Enqueue(posthog.Capture{
		DistinctId: "user_123",
		Event:      "button_clicked",
		Properties: posthog.NewProperties().Set("plan", "pro"),
	})
}
```

## Share context across HTTP requests

Wrap your `net/http` handler with `NewRequestContextMiddleware` to put user, session, and request metadata on `r.Context()`. Downstream captures, exceptions, and flag evaluations share that context.

```go
handler := posthog.NewRequestContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	ctx := posthog.WithRequestContext(r.Context(), posthog.RequestContext{
		DistinctId: userID, // override with your authenticated user ID
	})

	flags, err := posthog.EvaluateFlagsWithContext(ctx, client, posthog.EvaluateFlagsPayload{})
	if err == nil && flags.IsEnabled("new-checkout") {
		// branch on flag
	}

	_ = posthog.EnqueueWithContext(ctx, client, posthog.Capture{
		Event: "checkout_started",
		Flags: flags.OnlyAccessed(),
	})
}))
```

The middleware attaches `$current_url`, `$request_method`, `$request_path`, `$user_agent`, and `$ip`. It also reads `X-PostHog-Distinct-Id` and `X-PostHog-Session-Id` by default.

Pass `WithCapturePanics(client)` to capture handler panics as exceptions before re-panicking.

Calls inside a request context inherit these fields:

| Call | Inherited from `RequestContext` |
| --- | --- |
| `EnqueueWithContext` (`Capture`, `Exception`) | `DistinctId` (else personless UUID by default), `SessionId` (`$session_id`), `Properties`, `Options` |
| `EnqueueWithContext` (`Identify`, `Alias`) | `SessionId` (`$session_id`), `Properties` (into `EventProperties`), `Options` (never `DistinctId` or `process_person_profile`) |
| `EnqueueWithContext` (`GroupIdentify`) | `DistinctId` (else `$<Type>_<Key>`), `Properties` (into `EventProperties`), `Options` (never `SessionId` or `process_person_profile`) |
| `EvaluateFlagsWithContext` | `DistinctId` when empty (never generates a personless ID, returns `ErrNoDistinctID`) |

Tracing headers are untrusted client data, so don't treat them as authentication. Pass an authenticated `DistinctId` for authorization or sensitive decisions, or disable header capture with `WithCaptureTracingHeaders(false)` while keeping request metadata.

## Flush in short-lived runtimes

Serverless Go runtimes (AWS Lambda, Cloud Run) can freeze right after a handler returns. Reuse one client across invocations and call `client.FlushWithContext(ctx)` before returning.

Save `Close()` or `CloseWithContext(ctx)` for process exit. After `Close`, `Enqueue`, `EnqueueAI`, `Flush`, `FlushWithContext`, configured flag reloads, and repeated `Close` calls return `ErrClosed`, and `Emails()` requests fail with `client_closed`.

## Handle delivery errors

`Enqueue` only returns synchronous queue or validation errors (`ErrClosed`, `FieldError`, `ErrQueueFull`, or `ErrSDKDisabled`). When the queue is full, `Enqueue` drops the event, returns `ErrQueueFull`, and doesn't trigger `Callback.Failure`.

Async delivery failures, per-event capture drops (including HTTP 200 partial rejections), and local serialization or size errors go to `Config.Callback`. Inspect them with `errors.As`:

```go
func (c myCallback) Failure(msg posthog.APIMessage, err error) {
	var eventErr *posthog.CaptureEventError
	var reqErr *posthog.CaptureRequestError
	var localErr *posthog.CaptureLocalError

	switch {
	case errors.As(err, &eventErr):
		// One event rejected on HTTP 200 (Result "drop" or retries exhausted)
	case errors.As(err, &reqErr):
		// Whole batch request failed (HTTP status, redirect, or network error)
	case errors.As(err, &localErr):
		// Refused before sending (unwraps ErrMessageTooBig and serialization errors)
	}
}
```

## Evaluate flags locally without a secret key

Local evaluation needs a key that can read flag definitions. On a platform that gives your service an OIDC identity, such as Kubernetes or Google Cloud, set `Config.WorkloadIdentity` instead of `SecretKey`. The SDK exchanges the platform's token for a short-lived PostHog token and refreshes it before it expires. An organization admin first adds a [trusted workload](https://posthog.com/docs/workload-identity/trusted-workloads) for the service.

```go
client, err := posthog.NewWithConfig("<ph_project_api_key>", posthog.Config{
	Endpoint: "https://us.i.posthog.com",
	WorkloadIdentity: &posthog.WorkloadIdentity{
		ProjectID:    12345,
		SubjectToken: posthog.FileSubjectToken("/var/run/secrets/posthog/token"),
	},
})
```

`SubjectToken` can also be `posthog.GCPSubjectToken()` on Google Cloud, or your own `SubjectTokenFunc`. Event capture and remote flag evaluation keep using the project token. Features that need a secret key, such as remote config payloads and `Client.Emails`, don't work with workload identity. See [workload identity in server SDKs](https://posthog.com/docs/workload-identity/server-sdks).

## Companion modules

Optional integrations live in separate Go modules in this repository, so they don't add dependencies to the core module:

- **OpenTelemetry (`github.com/posthog/posthog-go/otel/v2`).** Exports AI spans (`SpanProcessor`, `Exporter`) and attaches PostHog context IDs to application spans (`ContextSpanProcessor`, `NewRequestContextMiddleware`).
- **MCP analytics (`github.com/posthog/posthog-go/v2/posthogmcp`, `posthogmcpsdk/v2`, `posthogmcpgo/v2`).** Instruments Model Context Protocol tool calls and server events.
- **Laravel for Go (`github.com/posthog/posthog-go/posthoglaravel/v2`).** Adds request context, exception capture, feature flags, and queued job context to [Laravel for Go](https://laravel.com/go) applications. See its [README](../posthoglaravel/README.md).
