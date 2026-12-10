---
"posthog-go": patch
---

Update dependencies with security advisories. All modules now use `github.com/andybalholm/brotli` v1.2.7. The `otel` and MCP adapter modules also use `github.com/klauspost/compress` v1.20.2, and the MCP adapters use `golang.org/x/text` v0.41.0 and `golang.org/x/sys` v0.44.0. The `otel` module moves to OpenTelemetry v1.47.0 and `golang.org/x/net` v0.62.0, which require Go 1.26, so the `otel` module now requires Go 1.26. The core SDK still requires Go 1.24 and the MCP adapters keep their minimum Go versions.
