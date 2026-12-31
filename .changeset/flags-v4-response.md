---
"posthog-go": minor
---

Request `/flags?v=4` and read its typed flag records. Getters and events return the same values as before, and servers without v4 keep working. A flag record that can't be read now reads as `false`, with `$feature_flag_error: "evaluation_failed"`, instead of failing the whole response. The `/flags` body now always has `geoip_disable`, also when it is `false`.
