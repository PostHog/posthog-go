---
"posthog-go": patch
---

`posthogmcp` no longer keeps a credential that a long `$mcp_intent` ran past both bounded scan cuts. A credential's JSON array (`{"token":["hunter2",true,...]}`) whose cuts land inside a later `true`, `null` or negative number is now redacted, as it was before the bounded scan. A JWT crossing the cut is dropped from the kept text. A PEM private-key block is redacted whole, including one cut off before its footer.
