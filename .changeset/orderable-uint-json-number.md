---
"posthog-go": patch
---

Local evaluation of `gt`, `gte`, `lt` and `lte` now treats `uint` and `json.Number` values as numbers, so a flag compared against one of them is evaluated locally instead of failing as not orderable.
