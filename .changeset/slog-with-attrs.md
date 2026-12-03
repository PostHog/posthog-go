---
"posthog-go": patch
---

`SlogCaptureHandler` now passes the attributes added with `logger.With` to its distinct ID, fingerprint, description and properties callbacks, nested under the groups opened with `logger.WithGroup`. They were forwarded to the wrapped handler only, so a captured exception lost them: a `user_id` set with `logger.With` could not be used as the distinct ID, `ErrorExtractor` did not find an error set with `logger.With("err", err)`, and `SlogAttrsAsProperties` did not copy them. They come after the log call's own attributes, which are passed as before and win when both set the same key; of two `logger.With` calls that set the same key, the later one wins.
