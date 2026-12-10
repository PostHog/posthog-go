---
"posthog-go": patch
---

MCP analytics now redacts credentials in relative URL references, as it already did in absolute URLs. A scheme-relative reference such as `//user:pass@host/doc` has its user info redacted, and a path-relative reference that carries a query or fragment, such as `/callback?code=...` or `?access_token=...`, has its credential fields redacted. This covers `$mcp_response`, error messages, exception text, every other sanitized property, and text cut at a property's length limit. A URL nested in a field value, such as `?next=https://...`, or one that follows another URL's `?` or `#` in the same run of text, is kept only when it is a plain address with no user info, query, or fragment; otherwise it is redacted whole. A URL field value that binds a credential with `=`, such as `?next=password=...`, is now redacted whole, as one that uses `;` already was.
