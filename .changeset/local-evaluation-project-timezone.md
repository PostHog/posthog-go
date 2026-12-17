---
"posthog-go": patch
---

Read dates without an offset, and relative date lookbacks, in the project's timezone during local feature flag evaluation. The definitions feed names the project's timezone in its top-level `timezone` field, which the SDK keeps with the definitions and through the external definition cache. A missing, malformed, or unresolvable timezone leaves dates read in UTC as before, and a wall-clock time skipped by a daylight saving transition is left to the flags service.
