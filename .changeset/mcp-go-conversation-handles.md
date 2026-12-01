---
"posthog-go": minor
---

posthogmcpgo: anchor stateless conversations with a `conversation_id` handle, as posthogmcpsdk does, so one agent conversation over stateless streamable HTTP stays in one `$session_id`. With default options, every tool's `tools/list` entry gains an optional `conversation_id` argument on every transport (ChatGPT's listing omits it), and a stateless call that has no client conversation id, handle or transport session gets a final `{"conversation_id":"<handle>"}` text block in its result. This changes your published tool definitions; if your server is listed in the Claude directory, it may be re-reviewed. Turn it off with `WithConversationID(false)`. ChatGPT, which names its conversation in `_meta`, is advertised no `conversation_id` and minted no handle. Core `posthogmcp` also adds `ConversationSessionID`, which derives the canonical `$session_id` from a UUIDv7 handle.
