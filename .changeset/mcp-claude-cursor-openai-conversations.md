---
"posthog-go": minor
---

posthogmcpsdk, posthogmcpgo: group Claude, Cursor and other `openai-mcp/` client calls by the conversation id each sends in `_meta` (`com.anthropic/session`, `gen_ai.conversation.id`, `openai/session`). In posthogmcpsdk these clients keep the `conversation_id` handle for calls that carry no id.
