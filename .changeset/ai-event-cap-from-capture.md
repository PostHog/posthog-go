---
"posthog-go": minor
---

The AI lane learns its per-event size cap from capture's `PostHog-Max-Event-Bytes` response header and from the `limit` on an `ai_event_too_big` result, starting at 12,000,000 bytes instead of 8 MiB. A new `Config.CaptureAIMaxEventBytes` (1 to 48,000,000) sets the limit until a cap is learned, then the smaller of the two applies, with one warning when the option is above the learned cap. An AI event over the limit, or one capture refuses for size, is now sent without `$ai_input`, `$ai_output`, `$ai_output_choices`, `$ai_input_state`, `$ai_output_state` and `$ai_tools` instead of being dropped, once, with `$ai_content_removal_reason` and `$ai_event_bytes_before_removal` set. A single-event 413 is handled the same way. The resend spends no retry and waits for no backoff unless retry events go with it.

`CaptureAIMaxEventBytes` caps the serialized properties, as capture measures them, and the SDK allows 64 KiB more for the rest of the event. Callback.Success reports an event delivered without its content.
