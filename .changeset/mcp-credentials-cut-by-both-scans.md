---
"posthog-go": patch
---

`posthogmcp` no longer keeps a credential that a long `$mcp_intent` ran past both bounded scan cuts. A credential's JSON array (`{"token":["hunter2",true,...]}`) whose cuts land inside a later `true`, `false`, `null` or negative number is redacted again, as it was before the bounded scan. A JWT crossing the cut is dropped from the kept text, like a URL whose user info runs past it. In an input_required message, a card number glued to such a word is no longer kept in part, and a URL whose user info the message limit cuts is dropped.
