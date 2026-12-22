---
"posthog-go": patch
---

Events no longer include properties PostHog does not store. Captured events no longer carry `$active_feature_flags`, from a `Flags` snapshot or `SendFeatureFlags`, and `$feature_flag_called` events from a snapshot no longer carry `$feature_flag_payload`. `$feature/<key>` is still attached, `GetFlagPayload` still returns the payload, and a value you set yourself under one of these names is still sent.
