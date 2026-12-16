---
"posthog-go": minor
---

Local evaluation now reloads flag definitions every 30 seconds by default, and `DefaultFeatureFlagsPollingInterval` is now `30 * time.Second`. A positive interval below 5 seconds is raised to 5 seconds with a warning, as is a delay below 5 seconds returned by `NextFeatureFlagsPollingTick` (warned once). Set `Config.DefaultFeatureFlagsPollingInterval` to the new `FeatureFlagsPollingDisabled`, or any negative duration, to disable automatic polling. Definitions still load once at startup and on `ReloadFeatureFlags`, and no polling timer runs, even after a failed load. Zero still means the default.

**Breaking changes:**

- The default polling interval drops from 5 minutes to 30 seconds, so clients that don't set `Config.DefaultFeatureFlagsPollingInterval` fetch definitions 10 times as often. To keep the old interval, set it to `5 * time.Minute`.
- A negative `Config.DefaultFeatureFlagsPollingInterval` used to fetch definitions continuously. It now disables automatic polling.
- A positive interval below 5 seconds, or a `NextFeatureFlagsPollingTick` result below 5 seconds, used to poll at that rate. It now polls every 5 seconds and logs a warning.
