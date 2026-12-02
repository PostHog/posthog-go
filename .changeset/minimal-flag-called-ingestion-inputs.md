---
"posthog-go": patch
---

Minimal `$feature_flag_called` events keep the ingestion inputs `$ip`, `$raw_user_agent`, `$host`, `$timezone` and `$cookieless_extra` whenever the full event carries them. A flag call made inside a request integration keeps the visitor's `$ip` instead of taking the server's GeoIP location, and a flag call in cookieless mode keeps the cookieless inputs the app attaches. `$current_url` and the other request properties are still stripped.
