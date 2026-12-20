---
"posthog-go": patch
---

Bound and recover `FlagDefinitionCacheProvider` calls. The SDK now waits up to 10 seconds for each provider call, including `Shutdown`, and recovers panics. A call that times out or panics is logged and treated as failed: a fetch decision falls back to fetching from PostHog, a read counts as a cache miss, and loaded definitions are kept. A provider that ignores its context can no longer stall flag polling or block local evaluation, and `Close` with no `ShutdownTimeout` no longer hangs on a provider `Shutdown` that never returns. If a provider call is still stuck after its 10 seconds, `Close` doesn't wait for it again, and the provider's `Shutdown` runs once that call returns, at most once and after every other call. If `CloseWithContext` or `ShutdownTimeout` expires first, `Shutdown` still runs in the background with its own 10-second context instead of failing on the expired one. No flag definitions fetch starts once `Close` begins.
