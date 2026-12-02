---
"posthog-go": patch
---

Local evaluation no longer buckets a device-bucketed flag on the distinct id or an empty device id when `DeviceId` is missing. A person condition whose result depends on the hash is now inconclusive with `missing_context`, so the flag falls back to `/flags` or is reported as unresolved, matching the flags service.
