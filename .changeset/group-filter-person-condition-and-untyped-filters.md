---
"posthog-go": patch
---

Local evaluation now matches the flags service in four more cases. A `group` condition filter without a `group_type_index` in a person-aggregated condition is an unsupported definition and falls back to `/flags`, instead of matching person properties. A filter whose `type` is omitted, null or empty is a person filter, including for known-absent keys and in group-aggregated conditions. A mixed-targeting group condition with a group key but no group properties evaluates its filters instead of always being unresolved. When a listed `$feature_enrollment/<flag key>` key skips enrollment and a holdout can't be decided, an unsupported filter in the release conditions is reported as `unsupported_definition`.
