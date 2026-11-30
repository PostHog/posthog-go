---
"posthog-go": minor
---

Add `FeatureFlagEvaluations.IsEnabledWithOptions` and `GetFlagWithOptions`, which read a flag from an `EvaluateFlags` snapshot and let one read skip its `$feature_flag_called` event with `SendFeatureFlagEvents: posthog.Ptr(false)`. `IsEnabled` and `GetFlag` are unchanged.
