---
'posthog-go': patch
---

Local evaluation of `semver_*` filters now follows the flags service: a pre-release such as `2.0.0-beta.1` sorts below `2.0.0`, ranges leave pre-releases out unless they name one, and a property that isn't a version doesn't match.
