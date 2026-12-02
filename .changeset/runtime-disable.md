---
"posthog-go": minor
---

Disable and enable a client at runtime with the new `Disabler` interface (`client.(posthog.Disabler)`). While disabled, capture, feature flag and email methods send nothing and return `ErrSDKDisabled`. Messages queued before `Disable` are still delivered. A client built with `Config.Disabled` and a valid project API key now starts disabled and turns on with `Enable()`. It makes no requests and loads no flag definitions until the first `Enable()`. A client without a valid project API key stays disabled.
