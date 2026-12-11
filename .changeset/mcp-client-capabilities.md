---
"posthog-go": minor
---

Record `$mcp_client_capabilities` on MCP events: the capabilities a request declares in `_meta` under `io.modelcontextprotocol/clientCapabilities`, as a sorted array of names. `posthogmcp.ToolCall` and `posthogmcp.EventContext` gain `RequestMeta` for manual capture, and `posthogmcpsdk` and `posthogmcpgo` fill it from each request.
