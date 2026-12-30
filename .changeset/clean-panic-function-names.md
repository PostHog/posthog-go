---
'posthog-go': patch
---

Fix panic capture sending argument values in stack frame function names, which made the same panic look different each time. Panics captured after upgrading group under new issues.
