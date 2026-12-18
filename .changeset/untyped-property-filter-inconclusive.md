---
"posthog-go": patch
---

Leave a flag whose condition has a property filter with an omitted, `null`, or empty-string `type` to the flags service instead of matching it against the person property of the same name. Local evaluation now stops resolving a flag the flags service resolves for nobody, including before the inactive check, feature enrollment, holdouts, and dependencies on such a flag.
