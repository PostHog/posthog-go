---
"posthog-go": patch
---

Fix `posthogmcpgo` never rotating a stdio or in-process session's `$session_id` after tool handler middleware registered before `Instrument` panics. The call now ends when its request returns, so the session expires after 30 minutes of inactivity as usual.
