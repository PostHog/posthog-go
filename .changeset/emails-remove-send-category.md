---
"posthog-go": patch
---

Deprecate `CodeEmail.Category`. Code-sent emails are staying strictly transactional, and the server feature flag for categories on code sends is off. A `CodeEmail` that sets `Category` is now refused with `invalid_form` before any request and never sends the field; send marketing email through a PostHog workflow. Sends without `Category` are unchanged.
