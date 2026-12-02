---
"posthog-go": patch
---

`GetFeatureFlagResult` with `OnlyEvaluateLocally` now returns a nil result alongside the error when local evaluation is inconclusive, instead of a result with `Enabled: false`. The `$feature_flag_called` event for that read now reports no response instead of `false`.
