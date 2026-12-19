---
"posthog-go": patch
---

Stop reading Go-only number spellings such as `1_0` and `0x1p3` as numbers in local `gt`, `gte`, `lt` and `lte` flag conditions. They now fall back to the flags service like any other non-numeric string, instead of comparing as 10 and 8.
