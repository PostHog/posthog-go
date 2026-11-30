---
"posthog-go": patch
---

Fix `GetAllFlags` to fall back to `/flags` when flag definitions are not loaded, and to return no remote values when feature flags are quota limited.
