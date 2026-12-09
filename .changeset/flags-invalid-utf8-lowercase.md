---
"posthog-go": patch
---

Local flag evaluation now replaces invalid UTF-8 in property values with U+FFFD before lowercasing them, so a malformed value can no longer hit the golang.org/x/text infinite loop (GO-2026-5970). The replacement matches how the values are JSON-encoded when sent to PostHog.
