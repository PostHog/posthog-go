---
"posthog-go": patch
---

Local evaluation now evaluates a flag dependency in its own context, as the flags service does. A dependency on a flag with a different aggregation used to fall back to `/flags`. It now resolves locally with its own aggregation, properties, known-absent keys and bucketing identifier (the group key for a group-aggregated flag). A group-aggregated dependency whose group isn't passed is evaluated as it would be directly. Dependency evaluation nested more than 100 levels deep, such as through a cycle the dependency chains don't report, is inconclusive.
