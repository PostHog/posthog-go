---
"posthog-go": patch
---

Fix `EvaluateFlags` snapshots treating a flag the server failed to evaluate as disabled: the flag now has no value, payload or key, stays in `UnresolvedFlags` when local evaluation was inconclusive, and reports `evaluation_failed` with no response in `$feature_flag_called`.
