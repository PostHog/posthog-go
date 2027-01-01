---
"posthog-go": minor
---

Record `$mcp_response_bytes` on `$mcp_tool_call`: the size of the tool's result, as the UTF-8 bytes of its `content` and `structuredContent` as JSON, before redaction and truncation. With `WithCaptureResponses(false)` the size is still sent, rounded up to the next multiple of 1,024 bytes. Remove the property in `BeforeSend` to leave it out. `posthogmcp.ToolCall` gains `OmitResponse`, which sends only the rounded size of a manually captured `Response`.
