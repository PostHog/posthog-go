---
'posthog-go': minor
---

Add `github.com/posthog/posthog-go/laravel/v2`, a separate Go module that integrates PostHog with Laravel for Go v0.7.0 or later. `posthoglaravel.New()` configures a client from `POSTHOG_*` variables, runs each request with a PostHog request context that reaches queued jobs and background work, captures the failures Laravel reports and jobs that fail for good as `$exception` events, and flushes events on shutdown. `IdentifyUser` makes the logged-in user the distinct ID, `FEATURE_STORE=posthog` reads Laravel features from PostHog flags, `laravel_request` and `laravel_job` events are opt-in, `posthog:doctor` and `posthog:test` check the setup, and `posthoglaraveltest` records events in tests. The module needs Go 1.27, as Laravel for Go does.
