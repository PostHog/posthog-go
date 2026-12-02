---
"posthog-go": patch
---

Remove `Category` from `CodeEmail`. Code-sent emails are staying strictly transactional, so message category support on code sends is reverted. `v2.9.0` shipped it shortly before this decision while the server feature flag was disabled.
