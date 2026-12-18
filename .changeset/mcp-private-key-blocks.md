---
"posthog-go": patch
---

`posthogmcp` now redacts a PEM or PGP private key block whole, including one cut off before its footer. The word-level detectors split on spaces and the block's markers hold spaces, so a key's body used to reach events. A credential beside a block is still redacted.
