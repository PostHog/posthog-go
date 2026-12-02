---
"posthog-go": minor
---

Add `CodeEmail.Headers` and `CodeEmail.Tags`. `Headers` puts email headers, such as `X-Entity-Ref-ID`, on a code send. `Tags` labels the email's events, which PostHog returns as `$email_tags`. The client leaves out an empty map, and PostHog checks the names, values and limits.
