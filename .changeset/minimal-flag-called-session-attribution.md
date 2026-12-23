---
"posthog-go": patch
---

Keep the session-attribution properties on a minimal `$feature_flag_called` event, so a minimized flag call that is the first event of a session no longer blanks the session's campaign and channel attribution. The full `$referrer` stays stripped.
