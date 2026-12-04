---
"posthog-go": patch
---

Minimal `$feature_flag_called` events keep the ingestion inputs `$ip`, `$raw_user_agent`, `$host`, `$timezone` and `$cookieless_extra` whenever the full event carries them. A flag read from an `EvaluateFlagsWithContext` snapshot with request context keeps the request's `$ip`, so with GeoIP enabled (`DisableGeoIP: posthog.Ptr(false)`) the flag call no longer gets the server's GeoIP location. `GetFeatureFlag`, `IsFeatureEnabled`, `GetFeatureFlagResult`, `GetFeatureFlagPayload` and `EvaluateFlags` don't read request context, so their minimal events carry `$ip` only when the app sets it, for example in `DefaultEventProperties`. A flag call in cookieless mode keeps the cookieless inputs the app attaches. `$current_url` and the other request properties are still stripped.
