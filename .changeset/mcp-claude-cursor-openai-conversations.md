---
"posthog-go": minor
---

posthogmcpsdk, posthogmcpgo: group Claude, Cursor and other `openai-mcp/` client calls by the conversation id each sends in `_meta` (`com.anthropic/session`, `gen_ai.conversation.id`, `openai/session`). A request with an `openai-mcp/` User-Agent now reads `openai/session` even when its client name is `codex-mcp-client`, and no longer reads `sessionId`, so those calls move to a new session on upgrade. In posthogmcpsdk these clients keep the `conversation_id` handle for calls that carry no id.
