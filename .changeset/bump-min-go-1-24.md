---
"posthog-go": minor
---

Raise the minimum supported Go version to 1.24 (`go 1.24` in `go.mod`). Go 1.24 is the first release with post-quantum TLS key exchange (`X25519MLKEM768`), which PostHog's servers accept. Apps get it by default when their own `go.mod` declares `go 1.24` or later, or sets `godebug tlsmlkem=1`. Go 1.21 to 1.23 are no longer supported upstream.
