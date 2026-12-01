---
"posthog-go": patch
---

Read the `/flags` response's `quotaLimited` field. It was decoded from `quota_limited`, which the flags service never sends, so a project over its feature flag quota got its flags evaluated and returned as normal, and `$feature_flag_called` events never reported `quota_limited`. Quota-limited responses now return no flags, as the SDK intended.
