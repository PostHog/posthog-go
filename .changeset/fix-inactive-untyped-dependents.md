---
"posthog-go": patch
---

Keep inactive flags and experience-continuity flags from being overridden by `unresolved_dependency` when they depend on a flag with an untyped condition filter, preserve `unsupported_definition` precedence for such flags, and precompute untyped dependency lookups when flag definitions load.
