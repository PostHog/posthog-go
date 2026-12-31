---
'posthog-go': patch
---

Local evaluation of `semver_*` filters now follows the flags service, so some flags evaluate differently:

- A pre-release such as `2.0.0-beta.1` sorts below `2.0.0`, and ranges leave pre-releases out unless they name one of the same version.
- Leading zeros in the version numbers, such as `3.08`, are ignored instead of rejected.
- Build metadata takes part in `semver_eq`, `semver_neq`, `semver_gt`, `semver_gte`, `semver_lt` and `semver_lte`, but not in ranges.
- A property that isn't a version, now including `V1.2.3`, `" v1.2.3 "` and `1.2.3.4`, doesn't match. In a filter, such a value falls back to `/flags`.
