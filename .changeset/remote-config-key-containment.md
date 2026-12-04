---
"posthog-go": patch
---

`GetRemoteConfigPayload` keeps the flag key within one URL path segment. It percent-encodes the key, so a key with `/`, `?`, `#` or `%` no longer changes the request path or query, and it returns an error without sending a request for a key that is empty, `.` or `..`.
