---
"posthog-go": minor
---

Disable and enable a client at runtime with the new `Disabler` interface (`client.(posthog.Disabler)`). While disabled, capture, feature flag and email methods send nothing and return `ErrSDKDisabled`, as a client built with `Config.Disabled` does. Messages queued before `Disable` are still delivered.
