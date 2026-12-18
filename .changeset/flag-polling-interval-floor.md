---
"posthog-go": minor
---

Local evaluation now reloads flag definitions every 30 seconds by default, and `DefaultFeatureFlagsPollingInterval` is now `30 * time.Second`. Any other interval below 5 seconds, including a negative one, is raised to 5 seconds with a warning, as is a delay below 5 seconds returned by `NextFeatureFlagsPollingTick` (warned once). Set the new `Config.DisableFeatureFlagsPolling` to turn automatic polling off. Definitions still load once at startup and on `ReloadFeatureFlags`, and no polling timer runs, even after a failed load. Zero still means the default. With polling disabled, the client logs a warning at startup saying definitions refresh only through `ReloadFeatureFlags`, and if the initial load fails, flag reads retry it in the background, waiting 5 seconds after the first failure and doubling up to 60 seconds, until a load succeeds.

**Breaking changes:**

- The default polling interval drops from 5 minutes to 30 seconds, so clients that don't set `Config.DefaultFeatureFlagsPollingInterval` fetch definitions 10 times as often. Definition requests are billed, so this raises billed requests from about 8,640 to about 86,400 per instance per month. To keep the old interval, set it to `5 * time.Minute`.
- A negative `Config.DefaultFeatureFlagsPollingInterval` used to fetch definitions continuously. It now polls every 5 seconds and logs a warning. Use `Config.DisableFeatureFlagsPolling` to turn polling off.
- A positive interval below 5 seconds, or a `NextFeatureFlagsPollingTick` result below 5 seconds, used to poll at that rate. It now polls every 5 seconds and logs a warning.
