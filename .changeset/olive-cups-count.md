---
"posthog-go": minor
---

Add `DefaultValue` to `IsEnabledOptions`, so `FeatureFlagEvaluations.IsEnabledWithOptions` can resolve a flag with no value to a caller-chosen boolean instead of always `false`. A flag that has a value still wins over it.
