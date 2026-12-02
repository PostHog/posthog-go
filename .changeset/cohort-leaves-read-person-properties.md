---
"posthog-go": patch
---

Local evaluation now matches every property filter inside a dynamic cohort against the person properties and `PersonPropertyKeysKnownAbsent`, as the flags service does. This applies whatever the condition aggregates on and whatever the filter's `type` or `group_type_index`. A `group` filter in a cohort used to read the group properties of the condition's group, so a cohort in a group-aggregated condition could match on a group property the flags service never reads for cohorts.
