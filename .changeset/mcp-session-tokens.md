---
"posthog-go": minor
---

posthogmcp: `ReadSessionToken`, `TransportSessionID` and `ResolveClient` read PostHog session tokens and a request's own client identity. Both MCP adapters now give a replayed PostHog session token's session unchanged, and identify the client from the request's `_meta`, then the `MCP-Protocol-Version` header and a replayed session token, before `initialize`. posthogmcpsdk no longer reports go-sdk's synthesized `2025-03-26` protocol version for a stateless call with no handshake, and on go-sdk v1.8 stateless servers a replayed `Mcp-Session-Id` now gives a transport session. posthogmcpgo starts a new one-client session when a call arrives 30 minutes or more after the last one ended (was: more than).
