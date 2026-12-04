---
"posthog-go": minor
---

Raise the minimum supported Go version to 1.24 (`go 1.24` in `go.mod`). Go 1.24 is the first release with post-quantum TLS key exchange (`X25519MLKEM768`), which PostHog's servers accept. Apps get it by default when their own `go.mod` declares `go 1.24` or later, or sets `godebug tlsmlkem=1`. `go get` raises your module's `go` line to 1.24, which also changes Go's language and GODEBUG defaults for your app (for example per-iteration loop variables, `asynctimerchan`, and `tlsmlkem`).
