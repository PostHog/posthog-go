---
"posthog-go": minor
---

Local evaluation now reloads flag definitions every 30 seconds by default, down from 5 minutes, so `DefaultFeatureFlagsPollingInterval` is now `30 * time.Second`. Set `Config.DefaultFeatureFlagsPollingInterval` to keep the previous interval. A positive interval below 5 seconds is raised to 5 seconds with a warning, as is a delay below 5 seconds returned by `NextFeatureFlagsPollingTick` (warned once). Set `Config.DefaultFeatureFlagsPollingInterval` to the new `FeatureFlagsPollingDisabled`, or any negative duration, to disable automatic polling: definitions still load once at startup and on `ReloadFeatureFlags`, and no polling timer runs, even after a failed load. Zero still means the default.
