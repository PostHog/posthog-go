---
"posthog-go": patch
---

The MCP adapters `posthogmcpsdk` and `posthogmcpgo` fold a minted conversation handle into a tool result that is exactly one text block holding a JSON object without its own `conversation_id`, as a `conversation_id` key spliced into the text. The tool's other bytes stay as written. Any other result still gets the separate `{"conversation_id":"<handle>"}` block. Clients that read only one text block, such as Gemini, no longer lose the first tool result of a conversation. A handle in either form counts as delivered, and `$mcp_response` records the tool's own content.
