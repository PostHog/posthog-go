---
"posthog-go": minor
---

Add `Config.WorkloadIdentity`, which fetches local evaluation flag definitions with a short-lived PostHog token instead of a long-lived `SecretKey`. The SDK exchanges the platform's OIDC token for a PostHog token and refreshes it before it expires. `FileSubjectToken` reads the OIDC token from a file, such as a Kubernetes projected service account token, `GCPSubjectToken` gets it from the Google Cloud metadata server, and any `SubjectTokenFunc` can supply it from elsewhere. A failed exchange never stops flag evaluation. Event capture and remote flag evaluation still use the project API key.
