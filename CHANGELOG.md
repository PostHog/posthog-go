## Unreleased

## 2.25.0

### Minor Changes

- efebdf7: Add `Config.SuperProperties`, properties added to every event. `DefaultEventProperties` is deprecated and still works.
  
  Add `Config.SuperOptions`, capture options added to every event. `DefaultEventOptions` is deprecated and still works.

## 2.24.2

### Patch Changes

- 6998864: `posthogmcp` now redacts a PEM or PGP private key block whole, including one cut off before its footer. The word-level detectors split on spaces and the block's markers hold spaces, so a key's body used to reach events. A credential beside a block is still redacted.

## 2.24.1

### Patch Changes

- 8b1fae4: Keep inactive flags and experience-continuity flags from being overridden by `unresolved_dependency` when they depend on a flag with an untyped condition filter, preserve `unsupported_definition` precedence for such flags, and precompute untyped dependency lookups when flag definitions load.

## 2.24.0

### Minor Changes

- e1bb960: The AI lane learns its per-event size cap from capture's `PostHog-Max-Event-Bytes` response header and from the `limit` on an `ai_event_too_big` result, starting at 12,000,000 bytes instead of 8 MiB. A new `Config.CaptureAIMaxEventBytes` (1 to 48,000,000) sets the limit until a cap is learned, then the smaller of the two applies, with one warning when the option is above the learned cap. An AI event over the limit, or one capture refuses for size, is now sent without `$ai_input`, `$ai_output`, `$ai_output_choices`, `$ai_input_state`, `$ai_output_state` and `$ai_tools` instead of being dropped, once, with `$ai_content_removal_reason` and `$ai_event_bytes_before_removal` set. A single-event 413 is handled the same way. The resend spends no retry and waits for no backoff unless retry events go with it.
  
  `CaptureAIMaxEventBytes` caps the serialized properties, as capture measures them, and the SDK allows 64 KiB more for the rest of the event. Callback.Success reports an event delivered without its content.

## 2.23.3

### Patch Changes

- 1083f8e: The MCP adapters `posthogmcpsdk` and `posthogmcpgo` fold a minted conversation handle into a tool result that is exactly one text block holding a JSON object without its own `conversation_id`, as a `conversation_id` key spliced into the text. The tool's other bytes stay as written. Any other result still gets the separate `{"conversation_id":"<handle>"}` block. Clients that read only one text block, such as Gemini, no longer lose the first tool result of a conversation. A handle in either form counts as delivered, and `$mcp_response` records the tool's own content.

## 2.23.2

### Patch Changes

- 0802bac: Bound and recover `FlagDefinitionCacheProvider` calls. The SDK now waits up to 10 seconds for each provider call, including `Shutdown`, and recovers panics. A call that times out or panics is logged and treated as failed: a fetch decision falls back to fetching from PostHog, a read counts as a cache miss, and loaded definitions are kept. A provider that ignores its context can no longer stall flag polling or block local evaluation, and `Close` with no `ShutdownTimeout` no longer hangs on a provider `Shutdown` that never returns. If a provider call is still stuck after its 10 seconds, `Close` doesn't wait for it again, and the provider's `Shutdown` runs once that call returns, at most once and after every other call, with the full 10 seconds and the caller's context values but not its deadline. If `CloseWithContext` or `ShutdownTimeout` expires first, `Shutdown` still runs in the background with its own 10-second context instead of failing on the expired one. No flag definitions fetch, workload identity token exchange retry, or definitions retry starts once `Close` begins.

## 2.23.1

### Patch Changes

- 1bfcbf1: Leave a flag whose condition has a property filter with an omitted, `null`, or empty-string `type` to the flags service instead of matching it against the person property of the same name. Local evaluation now stops resolving a flag the flags service resolves for nobody, including before the inactive check, feature enrollment, holdouts, and dependencies on such a flag.

## 2.23.0

### Minor Changes

- c166aa2: Local evaluation now reloads flag definitions every 30 seconds by default, and `DefaultFeatureFlagsPollingInterval` is now `30 * time.Second`. Any other interval below 5 seconds, including a negative one, is raised to 5 seconds with a warning, as is a delay below 5 seconds returned by `NextFeatureFlagsPollingTick` (warned once). Set the new `Config.DisableFeatureFlagsPolling` to turn automatic polling off. Definitions still load once at startup and on `ReloadFeatureFlags`, and no polling timer runs, even after a failed load. Zero still means the default. With polling disabled, the client logs a warning at startup saying definitions refresh only through `ReloadFeatureFlags`, and if the initial load fails, flag reads retry it in the background, waiting 5 seconds after the first failure and doubling up to 60 seconds, until a load succeeds.
  
  **Breaking changes:**
  
  - The default polling interval drops from 5 minutes to 30 seconds, so clients that don't set `Config.DefaultFeatureFlagsPollingInterval` fetch definitions 10 times as often. Definition requests are billed, so this raises billed requests from about 8,640 to about 86,400 per instance per month. To keep the old interval, set it to `5 * time.Minute`.
  - A negative `Config.DefaultFeatureFlagsPollingInterval` used to fetch definitions continuously. It now polls every 5 seconds and logs a warning. Use `Config.DisableFeatureFlagsPolling` to turn polling off.
  - A positive interval below 5 seconds, or a `NextFeatureFlagsPollingTick` result below 5 seconds, used to poll at that rate. It now polls every 5 seconds and logs a warning.

## 2.22.0

### Minor Changes

- 4c2ab6a: Exception events carry the metadata PostHog uses to link and label them. `ExceptionMechanism` gains `Type`, `Source`, `ExceptionId` and `ParentId`. `Enqueue` gives every `$exception_list` entry a mechanism with `exception_id`, and every later entry a `parent_id` and the type `chained`, reading an unlinked list as a chain, outermost first. A list whose own IDs form a valid tree keeps them and is sent depth first. An event sends at most 50 entries, the first ones in that order. `NewDefaultException` sends `$exception_level` `error` and a `generic`, handled, synthetic mechanism. The slog handler sends `$exception_source` `go.slog`, `$exception_level` from the record's level (`warning` for `slog.LevelWarn`) and a `logger`, handled mechanism; these two properties win over the ones `WithPropertiesFn` returns. The panic middleware's `$exception_source` changes from `panic` to `go.http_recover_middleware`, so update any insight or alert that filters on `panic`; it also sends `$exception_level` `error` and a `middleware`, unhandled mechanism.

## 2.21.3

### Patch Changes

- 3a2d582: `posthogmcp` no longer keeps a credential that a long `$mcp_intent` ran past both bounded scan cuts. A credential's JSON array (`{"token":["hunter2",true,...]}`) whose cuts land inside a later `true`, `false`, `null` or negative number is redacted again, as it was before the bounded scan. A JWT crossing the cut is dropped from the kept text, like a URL whose user info runs past it. In an input_required message, a card number glued to such a word is no longer kept in part, and a URL whose user info the message limit cuts is dropped.

## 2.21.2

### Patch Changes

- 2e8c0ae: Read dates without an offset, and relative date lookbacks, in the project's timezone during local feature flag evaluation. The definitions feed names the project's timezone in its top-level `timezone` field, which the SDK keeps with the definitions and through the external definition cache. A missing, malformed, or unresolvable timezone leaves dates read in UTC as before, and a wall-clock time skipped by a daylight saving transition is left to the flags service.

## 2.21.1

### Patch Changes

- 10feb9b: Fix `posthogmcpgo` never rotating a stdio or in-process session's `$session_id` after tool handler middleware registered before `Instrument` panics. The call now ends when its request returns, so the session expires after 30 minutes of inactivity as usual.

## 2.21.0

### Minor Changes

- ffa5888: posthogmcpgo: anchor stateless conversations with a `conversation_id` handle, as posthogmcpsdk does, so one agent conversation over stateless streamable HTTP stays in one `$session_id`. With default options, every tool's `tools/list` entry gains an optional `conversation_id` argument on every transport (ChatGPT's listing omits it), and a stateless call that has no client conversation id, handle or transport session gets a final `{"conversation_id":"<handle>"}` text block in its result. This changes your published tool definitions; if your server is listed in the Claude directory, it may be re-reviewed. Turn it off with `WithConversationID(false)`. ChatGPT, which names its conversation in `_meta`, is advertised no `conversation_id` and minted no handle. Core `posthogmcp` also adds `ConversationSessionID`, which derives the canonical `$session_id` from a UUIDv7 handle.

## 2.20.0

### Minor Changes

- e89a367: posthogmcp: `ReadSessionToken`, `TransportSessionID` and `ResolveClient` read PostHog session tokens and a request's own client identity. Both MCP adapters now give a replayed PostHog session token's session unchanged, and identify the client from the request's `_meta`, then the `MCP-Protocol-Version` header and a replayed session token, before `initialize`. posthogmcpsdk no longer reports go-sdk's synthesized `2025-03-26` protocol version for a stateless call with no handshake, and on go-sdk v1.8 stateless servers a replayed `Mcp-Session-Id` now gives a transport session. posthogmcpgo starts a new one-client session when a call arrives 30 minutes or more after the last one ended (was: more than).

## 2.19.0

### Minor Changes

- a9d0e1d: Add `Config.WorkloadIdentity`, which fetches local evaluation flag definitions with a short-lived PostHog token instead of a long-lived `SecretKey`. The SDK exchanges the platform's OIDC token for a PostHog token and refreshes it before it expires. `FileSubjectToken` reads the OIDC token from a file, such as a Kubernetes projected service account token, `GCPSubjectToken` gets it from the Google Cloud metadata server, and any `SubjectTokenFunc` can supply it from elsewhere. A failed exchange never stops flag evaluation. Event capture and remote flag evaluation still use the project API key.

## 2.18.3

### Patch Changes

- d780214: `SlogCaptureHandler` now passes the attributes added with `logger.With` to its distinct ID, fingerprint, description and properties callbacks, nested under the groups opened with `logger.WithGroup`. They were forwarded to the wrapped handler only, so a captured exception lost them: a `user_id` set with `logger.With` could not be used as the distinct ID, `ErrorExtractor` did not find an error set with `logger.With("err", err)`, and `SlogAttrsAsProperties` did not copy them. They come after the log call's own attributes, which are passed as before and win when both set the same key; of two `logger.With` calls that set the same key, the later one wins.

## 2.18.2

### Patch Changes

- 858a820: Stop redacting lowercase identifiers with a number in them, such as `orders_shipped_within_30_days` or `checkout_latency_seconds_p95`, as random secrets in `$mcp_parameters`, `$mcp_response`, and `$mcp_intent`. A lowercase value of up to 256 characters is kept when each segment is a word of up to 16 letters, one letter and a number (`p95`), a number (`30`), or a number of up to four digits with a short unit (`7d`). Lowercase passphrases and keys whose numbers are separate words, such as `vortex-17-jigsaw-quartz`, have the same shape and are now captured too. Uppercase values, mixed-case tokens, and passphrases with digits attached to words are redacted as before.
- ab7ae3d: Retry remote feature flag requests after DNS resolution failures.

## 2.18.1

### Patch Changes

- dd4ab15: Local evaluation of `gt`, `gte`, `lt` and `lte` now treats `uint` and `json.Number` values as numbers, so a flag compared against one of them is evaluated locally instead of failing as not orderable.

## 2.18.0

### Minor Changes

- d8f916f: Record `$mcp_client_capabilities` on MCP events: the capabilities a request declares in `_meta` under `io.modelcontextprotocol/clientCapabilities`, as a sorted array of names. `posthogmcp.ToolCall` and `posthogmcp.EventContext` gain `RequestMeta` for manual capture, and `posthogmcpsdk` and `posthogmcpgo` fill it from each request.

## 2.17.1

### Patch Changes

- 13af46f: MCP analytics now redacts credentials in relative URL references, as it already did in absolute URLs. A scheme-relative reference such as `//user:pass@host/doc` has its user info redacted, and a path-relative reference that carries a query or fragment, such as `/callback?code=...` or `?access_token=...`, has its credential fields redacted. This covers `$mcp_response`, error messages, exception text, every other sanitized property, and text cut at a property's length limit. A URL nested in a field value, such as `?next=https://...`, or one that follows another URL's `?` or `#` in the same run of text, is kept only when it is a plain address with no user info, query, or fragment; otherwise it is redacted whole. A URL field value that binds a credential with `=`, such as `?next=password=...`, is now redacted whole, as one that uses `;` already was.

## 2.17.0

### Minor Changes

- 91d9f78: Update dependencies with security advisories. All modules now use `github.com/andybalholm/brotli` v1.2.7. The `otel` and MCP adapter modules also use `github.com/klauspost/compress` v1.20.2, and the MCP adapters use `golang.org/x/text` v0.41.0 and `golang.org/x/sys` v0.44.0. The `otel` module moves to OpenTelemetry v1.47.0 and `golang.org/x/net` v0.62.0, which require Go 1.26, so the `otel` module now requires Go 1.26. The core SDK still requires Go 1.24 and the MCP adapters keep their minimum Go versions.

## 2.16.0

### Minor Changes

- 2d84b33: Export `posthogmcp` constants for the `$mcp_error_type` categories that PostHog's MCP Analytics groups failed tool calls by.

## 2.15.1

### Patch Changes

- f1d6572: Local flag evaluation now replaces invalid UTF-8 in property values with U+FFFD before lowercasing them, so a malformed value can no longer hit the golang.org/x/text infinite loop (GO-2026-5970). The replacement matches how the values are JSON-encoded when sent to PostHog.

## 2.15.0

### Minor Changes

- 4e8693e: posthogmcp: record what an `input_required` round asks and what the user chose. `$mcp_input_required` now carries `$mcp_parameters` and `$mcp_input_requests`: each elicitation, with personal data removed from its message and pre-filled form values dropped, and only the method of any other request. The event a retry produces carries `$mcp_input_responses`, which keeps only each answer's `accept`, `decline` or `cancel`. `InputRequired` takes `InputRequests`, `InputResponses`, `Parameters` and `OmitRequestContent`, and `ToolCall` takes `InputResponses`. `InputRequired.Methods` still works. `CaptureToolCall` given a round as its `Response` logs one warning and sends nothing, or the failed call without the round. `requestState` is no longer recorded in any `$mcp_response`, so a result such as `{"requestState": "..."}` is recorded as `{}`.
  
  posthogmcpsdk: send the new properties, apply `WithProperties` and `WithEventOptions` to `$mcp_input_required`, and record rounds on go-sdk v1.9.0, where they were failed tool calls. A call from a client on an earlier revision that go-sdk cannot get the answer from now has `$mcp_error_type: "input_required"`.
  
  posthogmcpgo: on mcp-go v1, send `$mcp_input_required` for rounds, which were counted as tool calls, with the same properties, and apply `WithProperties` and `WithEventOptions` to it. A call from a client on an earlier revision that mcp-go cannot get the answer from has `$mcp_error_type: "input_required"`. Both adapters require core `v2.15.0`, the release this changeset produces.

## 2.14.0

### Minor Changes

- 2b03bd6: Send the same email to up to 100 recipients with `Emails.Batch`, one email each, in one request, from a `TemplateEmailBatch` with `TemplateData` per recipient or a `CodeEmailBatch`. More than 100 recipients is an `invalid_recipients` error before anything is sent. The client waits at least 45 seconds for the answer. Each `BatchRecipient` has its own `IdempotencyKey`, given or made by the client, that every retry reuses. `SendBatchResult` holds a `BatchEmailResult` per recipient, in order, with `Status` `"queued"`, `"failed"` or `"unconfirmed"`; send an unconfirmed email again with the same key within 24 hours of the first request that used it, so it goes out once. A request PostHog refuses as a whole returns its `*EmailError` with a result that holds every recipient: a 413 `content_too_large`, also one without a code such as a proxy's, says to split the recipients into smaller batches, or to make the email smaller for one recipient, and a 400 `content_too_large` says the shared content is too large. After a lost answer, recipients stay unconfirmed even when PostHog refuses the retry, with PostHog's code on their error, its detail in `Why`, and a message that PostHog didn't confirm the email; the call's error says to read each recipient's result and send each unconfirmed email again with the same key. An unconfirmed recipient's message always says PostHog didn't confirm the email, so it may still go out. A 409 other than `batch_unavailable`, such as keys an earlier request still holds, leaves its recipients unconfirmed. So does a recipient's error without a code, whatever its status. `batch_unavailable` (409) says to send each email with `Send`. A `not_found` batch says PostHog found no template with the `TemplateID` or batch sends aren't available for the project, and to check the ID before sending each email with `Send`.
  
  **Breaking for custom implementations of `Emails`.** A type that implements `Emails` itself, such as a hand-written mock, now needs a `Batch` method.
- bc3ed1a: Schedule a transactional email with `ScheduledAt` on `TemplateEmail` and `CodeEmail`, at most 7 days ahead. The client rounds the time up to the next millisecond and sends the same time on every retry. `SendEmailResult` gains `Status` (`"scheduled"` or `"queued"`) and `ScheduledAt`, and `Emails.Get` reads `"scheduled"` until the email goes out. Only PostHog Cloud schedules emails: on any other app host, such as a self-hosted PostHog, a reverse proxy, or a PostHog Cloud host with credentials or a query in its URL, `Send` returns `scheduling_requires_cloud`, named `EmailErrorApplication`, before any request, attachment uploads included. A scheduled send whose answer doesn't confirm the time, or says the email goes out now while the time is more than a minute after the send's first attempt on the client's clock, counted from the first send request and not from attachment uploads, also on a same-key replay, returns `schedule_not_confirmed`, with the accepted email's ID in the new `EmailError.MessageID`.

## 2.13.1

### Patch Changes

- 59c97cf: `GetRemoteConfigPayload` keeps the flag key within one URL path segment. It percent-encodes the key, so a key with `/`, `?`, `#` or `%` no longer changes the request path or query, and it returns an error without sending a request for a key that is empty, `.` or `..`.

## 2.13.0

### Minor Changes

- 36af540: Raise the minimum supported Go version to 1.24 (`go 1.24` in `go.mod`). Go 1.24 is the first release with post-quantum TLS key exchange (`X25519MLKEM768`), which PostHog's servers accept. Apps get it by default when their own `go.mod` declares `go 1.24` or later, or sets `godebug tlsmlkem=1`. `go get` raises your module's `go` line to 1.24, which also changes Go's language and GODEBUG defaults for your app (for example per-iteration loop variables, `asynctimerchan`, and `tlsmlkem`).

## 2.12.3

### Patch Changes

- ad3ab94: Fix a crash (`found bad pointer in Go heap` or a nil pointer panic) when local flag evaluation compares `exact` or `is_not` properties that hold lists or objects while other goroutines run. String encoding in that comparison no longer uses go-json's `MarshalNoEscape`.
  
  Local `exact` and `is_not` matching on lists and objects no longer escapes `<`, `>`, `&`, U+2028 or U+2029 inside strings, so it now matches the flags service.

## 2.12.2

### Patch Changes

- 2b110fd: Minimal `$feature_flag_called` events keep the ingestion inputs `$ip`, `$raw_user_agent`, `$host`, `$timezone` and `$cookieless_extra` whenever the full event carries them. A flag read from an `EvaluateFlagsWithContext` snapshot with request context keeps the request's `$ip`, so with GeoIP enabled (`DisableGeoIP: posthog.Ptr(false)`) the flag call no longer gets the server's GeoIP location. `GetFeatureFlag`, `IsFeatureEnabled`, `GetFeatureFlagResult`, `GetFeatureFlagPayload` and `EvaluateFlags` don't read request context, so their minimal events carry `$ip` only when the app sets it, for example in `DefaultEventProperties`. A flag call in cookieless mode keeps the cookieless inputs the app attaches. `$current_url` and the other request properties are still stripped.

## 2.12.1

### Patch Changes

- 400eb9c: Deprecate `CodeEmail.Category`. Code-sent emails are staying strictly transactional, and the server feature flag for categories on code sends is off. A `CodeEmail` that sets `Category` is now refused with `invalid_form` before any request and never sends the field; send marketing email through a PostHog workflow. Sends without `Category` are unchanged.

## 2.12.0

### Minor Changes

- f3f1f9a: Disable and enable a client at runtime with the new `Disabler` interface (`client.(posthog.Disabler)`). While disabled, capture, feature flag and email methods send nothing and return `ErrSDKDisabled`. Messages queued before `Disable` are still delivered. A client built with `Config.Disabled` and a valid project API key now starts disabled and turns on with `Enable()`. It makes no requests and loads no flag definitions until the first `Enable()`. A client without a valid project API key stays disabled.

### Patch Changes

- 568a67d: Local evaluation now matches every `person` or `group` filter inside a dynamic cohort against the person properties and `PersonPropertyKeysKnownAbsent`, as the flags service does. This applies whatever the condition aggregates on and whatever the filter's `group_type_index`. A `group` filter in a cohort used to read the group properties of the condition's group, so a cohort in a group-aggregated condition could match on a group property the flags service never reads for cohorts.
- 607ee3b: Local evaluation no longer buckets a device-bucketed flag on the distinct id or an empty device id when `DeviceId` is missing. A person condition whose result depends on the hash is now inconclusive with `missing_context`, so the flag falls back to `/flags` or is reported as unresolved, matching the flags service.
- 9f09a12: `GetFeatureFlagResult` with `OnlyEvaluateLocally` now returns a nil result alongside the error when local evaluation is inconclusive, instead of a result with `Enabled: false`. The `$feature_flag_called` event for that read now reports no response instead of `false`.

## 2.11.0

### Minor Changes

- 0885b53: Add `CodeEmail.Headers` and `CodeEmail.Tags`. `Headers` puts email headers, such as `X-Entity-Ref-ID`, on a code send. `Tags` labels the email's events, which PostHog returns as `$email_tags`. The client leaves out an empty map, and PostHog checks the names, values and limits.

## 2.10.1

### Patch Changes

- e90ddea: Feature flag payloads that aren't valid JSON now read as no payload instead of being returned as a raw string. `GetFeatureFlagPayload`, `GetFeatureFlagResult().RawPayload` and `EvaluateFlags(...).GetFlagPayload` return the empty payload and log a warning when a flag's stored payload can't be parsed, so callers no longer receive a string that `json.Unmarshal` (or `GetPayloadAs`) is guaranteed to reject. The flag's value and other flags' payloads are unaffected.

## 2.10.0

### Minor Changes

- 2316d8d: Add `PersonPropertyKeysKnownAbsent` and `GroupPropertyKeysKnownAbsent` to `FeatureFlagPayload`, `FeatureFlagPayloadNoKey`, `EvaluateFlagsPayload` and `SendFeatureFlagsOptions`. They list property keys you know a person or group doesn't have. Local evaluation treats a listed key as absent, even when you also pass a value for it. For a supported operator, `is_not_set` and the negated operators (`is_not`, `not_icontains`, `not_starts_with`, `not_ends_with`, `not_regex`) match, and every other operator doesn't, with no `/flags` fallback and without reading the condition value, so an invalid pattern or a malformed number, date or version doesn't change the result. An unsupported operator, or an omitted or null condition value, stays unresolved and can still fall back to `/flags`. Group keys only apply to their own group type. Remote `/flags` requests send the lists as `person_property_keys_known_absent` and `group_property_keys_known_absent`. Each list allows at most 1000 keys, per group type for groups. A longer list returns a `ConfigError` without evaluating or sending the request. For `Capture`, the error is logged and the event is sent without `$feature/<key>` properties and with an empty `$active_feature_flags`.
- 2316d8d: Add an optional `GroupTypeIndex` field to `FlagProperty`. This is an additive public field. A `group` condition filter with a `group_type_index` now reads the properties and known-absent keys of that group type, as the flags service does, instead of those of the group its condition aggregates on. When that group's key isn't passed, the supplied properties for it count as complete, so a missing key is absent. When the index has no group type in the mapping, the filter doesn't match if the call passes any group context, and otherwise reads no properties.

### Patch Changes

- 2316d8d: A `$feature_enrollment/<flag key>` person property listed in `PersonPropertyKeysKnownAbsent` now means the person isn't enrolled, even when a value is also passed, so the flag's holdout and release conditions decide it, as the flags service does.
- 2316d8d: Local evaluation now evaluates a flag dependency in its own context, as the flags service does. A dependency on a flag with a different aggregation used to fall back to `/flags`. It now resolves locally with its own aggregation, properties, known-absent keys and bucketing identifier (the group key for a group-aggregated flag). A group-aggregated dependency whose group isn't passed is evaluated as it would be directly. Dependency evaluation nested more than 100 levels deep, such as through a cycle the dependency chains don't report, is inconclusive. A `group` filter in a cohort with an omitted or null `group_type_index` now uses the known-absent keys of the group type its condition aggregates on.
- 2316d8d: Local evaluation now matches the flags service in four more cases. A `group` condition filter without a `group_type_index` in a person-aggregated condition is an unsupported definition and falls back to `/flags`, instead of matching person properties. A filter whose `type` is omitted, null or empty is a person filter, including for known-absent keys and in group-aggregated conditions. A mixed-targeting group condition with a group key but no group properties evaluates its filters instead of always being unresolved. When a listed `$feature_enrollment/<flag key>` key skips enrollment and a holdout can't be decided, an unsupported filter in the release conditions is reported as `unsupported_definition`.
- 2316d8d: Local evaluation now treats an empty group key in `Groups` as no group key, as the flags service does. Conditions on that group type, in a flag or a flag dependency, are skipped instead of matching or bucketing on the empty key, without a `/flags` fallback.
- 2316d8d: Local evaluation of a group-aggregated flag without a usable key for its group type now skips only the conditions on that group type, as the flags service does. A condition with `"aggregation_group_type_index": null` targets the person and is still evaluated, also when the flag is a dependency, so the flag can be `true`. With a group key, such a condition now reads person properties instead of the group's. A holdout that excludes anyone on a group flag without its group key is now inconclusive with `missing_context` and falls back to `/flags`, because the flags service would bucket it on an empty key.
- 2316d8d: Local evaluation now skips a group-aggregated flag's conditions on its group type when the call doesn't pass a key for that group type, as the flags service does, so a flag with only such conditions resolves `false`. It used to be inconclusive and fall back to `/flags`, or return an error with `OnlyEvaluateLocally`. A group key passed without the group properties a condition needs is still inconclusive and can still fall back to `/flags`. A flag with experience continuity is still unresolved.
- 2316d8d: Local evaluation now reads a `person` filter in a group-aggregated condition, at the top of the condition or in a cohort, from the person properties and person known-absent keys, as the flags service does. It used to read the group's properties, so a person filter could match on a group property of the same name.

## 2.9.1

### Patch Changes

- ca9945f: Preserve structured slog attributes on captured exceptions by resolving LogValuer values and encoding groups as nested properties.

## 2.9.0

### Minor Changes

- 49f0be5: `CodeEmail` takes a `Category`, the key of one of the project's message categories, such as `"newsletter"`, so code can send marketing email: PostHog skips recipients who opted out, fills `{{ unsubscribe_url }}`, and adds List-Unsubscribe headers.

### Patch Changes

- 8f239ca: Fix `EvaluateFlags` snapshots treating a flag the server failed to evaluate as disabled: the flag now has no value, payload or key, stays in `UnresolvedFlags` when local evaluation was inconclusive, and reports `evaluation_failed` with no response in `$feature_flag_called`.
- 31999cd: Fix `GetAllFlags` to fall back to `/flags` when flag definitions are not loaded, and to return no remote values when feature flags are quota limited.

## 2.8.0

### Minor Changes

- dc289bb: Add `FeatureFlagEvaluations.IsEnabledWithOptions` and `GetFlagWithOptions`, which read a flag from an `EvaluateFlags` snapshot and let one read skip its `$feature_flag_called` event with `SendFeatureFlagEvents: posthog.Ptr(false)`. `IsEnabled` and `GetFlag` are unchanged.

## 2.7.1

### Patch Changes

- 495cb88: Read the `/flags` response's `quotaLimited` field. It was decoded from `quota_limited`, which the flags service never sends, so a project over its feature flag quota got its flags evaluated and returned as normal, and `$feature_flag_called` events never reported `quota_limited`. Quota-limited responses now return no flags, as the SDK intended.

## 2.7.0

### Minor Changes

- 197bb08: posthogmcpsdk, posthogmcpgo: group Claude, Cursor and other `openai-mcp/` client calls by the conversation id each sends in `_meta` (`com.anthropic/session`, `gen_ai.conversation.id`, `openai/session`). A request with an `openai-mcp/` User-Agent now reads `openai/session` even when its client name is `codex-mcp-client`, and no longer reads `sessionId`, so those calls move to a new session on upgrade. In posthogmcpsdk these clients keep the `conversation_id` handle for calls that carry no id.
- edf5767: posthogmcpgo: group ChatGPT, Codex and VS Code calls by the conversation id each sends in `_meta`, and send `$mcp_session_source` on every event. A tool handler's context now carries the call's session and identity, so custom events captured with `posthog.EnqueueWithContext` land in the call's session.

### Patch Changes

- 109b914: `posthogmcp` no longer keeps part of an identifier that a long `$mcp_intent` or unknown tool name had cut in half before redaction. That text was cut at twice its limit before the redaction passes ran. A fragment such as `ada.lovelace@exampl` or `phc_Ab3dEf6hIj9` no longer matched its pattern, and once redactions earlier in the text shrank it, the fragment fell inside the kept limit. Long text now follows the sdk-specs bounded scan: it is redacted cut at its limit plus 1,024 bytes and cut at its limit, and only the common prefix is kept. An intent that is base64 data is now judged on its whole length, so it becomes the binary placeholder instead of its first 2,045 characters.
  
  A long intent no longer keeps the start of a URL whose user info both scans cut off before its `@`; the URL is dropped from the kept text. The binary check now follows the sdk-specs sample rule, reading only the first and last 1,024 characters, so its cost no longer grows with the intent.

## 2.6.0

### Minor Changes

- 3b9b795: posthogmcpsdk: group ChatGPT, Codex and VS Code calls by the conversation id each sends in `_meta`, ahead of conversation handles and transport sessions, and send `$mcp_session_source` on every event. ChatGPT's `tools/list` has no `conversation_id` argument and its calls are minted no handle. A tool handler's context now carries the call's session and identity, so custom events captured with `posthog.EnqueueWithContext` land in the call's session.
  
  posthogmcpsdk: a one-client session now lasts across overlapping calls, rotates once 30 minutes or more have passed since its last call ended, and is never evicted while a call runs. Both adapters require core `v2.5.0`, the release this stack's changesets produce.

## 2.5.0

### Minor Changes

- 3a77b3c: posthogmcp: send `$mcp_session_source` on every MCP event, and read the conversation ids ChatGPT, Codex and VS Code send in `_meta` with `ReadClientConversation`. `ToolCall.SessionSource` and `EventContext.SessionSource` say what chose the session. A client conversation id outranks a conversation handle, and a host session keeps the handle in `$mcp_conversation_id`. `WithCallContext` puts a call's session and identity on the context its handler captures custom events with.

## 2.4.0

### Minor Changes

- c6d6bcc: Select experiment scorer versions and manage experiment formulas and suite defaults for offline evaluations.

## 2.3.1

### Patch Changes

- e37582b: Local evaluation treats a filter type it cannot evaluate, such as a cohort's `person_metadata` filter on first seen, as inconclusive instead of matching it against a person property with the same key. A later condition can still decide the flag, and otherwise it falls back to `/flags`.

## 2.3.0

### Minor Changes

- 40661dd: Local evaluation supports early-access feature enrollment. For a flag with `feature_enrollment`, the person property `$feature_enrollment/<flag key>` decides the flag before holdouts and release conditions: `true` or `"true"` is enrolled, any other value is opted out, and without it the flag falls back to `/flags`. Adds `Filter.FeatureEnrollment`

## 2.2.1

### Patch Changes

- 0323f6d: Stop dropping a capture batch when its submit timeout has already expired but the batch queue still has room.

## 2.2.0

### Minor Changes

- f619405: Add the `ai/evaluations` package for revision-pinned datasets, versioned reported and composite scorers, and resumable offline experiments with acknowledged uploads and revision-checked corrections.

## 2.1.1

### Patch Changes

- 80e5df4: Send transactional emails, attachment uploads and email status reads through `/api/messaging/` instead of `/api/projects/@current/messaging/`. PostHog takes the project from the project secret key, and the `@current` routes are going away. Needs PostHog Cloud, or a self-hosted PostHog from 2026-11-18 or later. Older self-hosted versions answer these calls with a 404.

## 2.1.0

### Minor Changes

- b17c59b: Add `ReloadFeatureFlagsWithContext`, which fetches local feature flag definitions and returns once they are in use, or with the error that kept them from loading. Reach it through the new `FlagReloader` interface (`client.(posthog.FlagReloader)`), so implementations and mocks of `Client` are unaffected. A quota-limited definitions response returns `ErrFlagDefinitionsQuotaLimited`. `ReloadFeatureFlags` still only schedules the fetch.

## 2.0.0

### Major Changes

- fc05013: Add `Client.EnqueueAI`, which sends to PostHog's dedicated AI capture endpoint on an isolated lane with its own queue, batching, retry state, compression, upload timeout and size limits. `Flush` and `FlushWithContext` also wait for the AI lane once it has started. See `docs/migration-v2.md`.
- fc05013: Capture requests follow only `307` and `308` redirects to the same scheme, host and port as `Endpoint`, at most 5 times, with the same body and headers. Any other redirect fails the batch without a retry, with a `CaptureRequestError` that carries the redirect's status. In posthog-go 1.x.x the SDK followed up to 10 redirects of any kind to any host. See `docs/migration-v2.md`.
- fc05013: Capture v1 is now the only capture path. The legacy `/batch/` pipeline and the `Config.CaptureMode` switch that selected between them are removed.
  
  See [the migration guide](docs/migration-v2.md) for the full details.
  
  ### Breaking changes
  
  - `Config.CaptureMode`, the `CaptureMode` type, and `CaptureModeLegacy`/`CaptureModeAnalyticsV1` are removed. Delete the field. There is nothing to opt into.
  - `CompressionZstd`, `CompressionDeflate` and `CompressionBrotli` are now valid unconditionally. Configurations that previously failed validation with "requires CaptureModeAnalyticsV1" now succeed.
  
  ### Behavior changes
  
  These apply to every caller on upgrade, and none of them produce a compile error.
  
  - **Events go to `POST /i/v1/analytics/events` instead of `POST /batch/`.** Reverse proxies and egress allowlists pinned to `/batch/` must be updated.
  - **Authentication moves from the request body to `Authorization: Bearer`.** The project API key is no longer sent as an `api_key` body field.
  - **Delivery results are per event, not per batch.** Only the events the backend asks to retry are re-sent, and `Callback.Failure` can now fire on an HTTP 200 for an individual event that was dropped. Failures carry typed `*CaptureEventError`, `*CaptureRequestError` and `*CaptureLocalError` values.
  - **Retries changed.** Capture retries `404`, `408`, `429`, `500`, `502`, `503` and `504`, plus network errors. `404` is now retried, and other `5xx` statuses are now terminal. Billing limits arrive as a terminal `402`. `Retry-After` is honoured but clamped to `Config.MaxRetryBackoff` (default 30s).
  - **`$lib` and `$lib_version` are sent as they are when the event is sent.** Every event carries them, `posthog-go` and the SDK version by default. A `$lib` or `$lib_version` you set in the event, the request context or `DefaultEventProperties` wins key by key, like any other property, so set both in the same place. When no non-empty string `$lib` is set, the SDK sets both. It adds only its version when `$lib` is `posthog-go`. `BeforeSend` sees both and can change or remove them. PostHog uses the `PostHog-Sdk-Info` header only for events without a `$lib`. In posthog-go 1.x.x the default `/batch/` path overwrote a `$lib` you set.
  - **Values you set now win over the values the SDK adds.** `$is_server`, `$geoip_disable`, `$os`, `$os_version`, `$os_distro` and `$go_version` fill only keys the event, the request context and `DefaultEventProperties` left unset, before `BeforeSend`. The `$feature/<key>` and `$active_feature_flags` properties from a `Flags` snapshot or `SendFeatureFlags` fill the same way, under the event, the request context and `DefaultEventProperties`. Previously the SDK overwrote the values you set for `$is_server`, `$geoip_disable` and the system properties. For flag properties, only `SendFeatureFlags` overwrote a value set on the event or in the request context, and `DefaultEventProperties` already beat the flag values. A `$geoip_disable: false` default now turns GeoIP lookup back on for events, even with `Config.DisableGeoIP` on.
  - **Compression is stricter.** `gzip`, `deflate`, `br` and `zstd` are accepted via `Content-Encoding`. The legacy `lz64`/`base64` encodings and the `?compression=` query parameter are gone.
  - **Some invalid events are now rejected individually** rather than failing the batch: event names and distinct IDs over 200 bytes, and `$performance_event`.
- fc05013: Make New return (Client, error), like NewWithConfig. Both constructors return a nil client and an error only for invalid configuration. An empty or personal (phx_) project API key gives a disabled client and a nil error, and logs an error. Add Config.Disabled to build a disabled client for tests and local development. posthogmcpsdk.NewMiddleware and Instrument no longer panic on nil analytics. They report one error and pass every request through unchanged.
- fc05013: Add an `Options` field to every message type for per-event capture options, such as `process_person_profile`. The SDK sends options unchanged and PostHog validates them, on both `Enqueue` and `EnqueueAI`. Legacy option properties still work, but an option overrides its legacy property. Use options. See `docs/migration-v2.md`.
- fc05013: `Groups` is now `map[string]string`, and `Groups.Set` takes a string value. Convert a numeric group ID with `strconv.FormatInt`, which keeps its feature flag bucketing. See [the migration guide](docs/migration-v2.md#convert-group-keys).
- fc05013: Minimal `$feature_flag_called` events are trimmed to their fixed set of properties before `BeforeSend`, so the hook sees the trimmed set and the properties it adds are sent. In posthog-go 1.x.x the trim ran after `BeforeSend` and removed them. See `docs/migration-v2.md`.
- fc05013: Add `Config.DefaultEventOptions` and `RequestContext.Options`, so capture options can be set for every event and for a request. Request-context values, `Config.DefaultEventProperties` and `Config.DefaultEventOptions` now fill only keys the event left unset, before `BeforeSend`. In posthog-go 1.x.x a default property overwrote the event's value. `BeforeSend` sees the filled values and can change or remove them. `$set`, `$set_once`, `$groups` and `$group_set` fill one level deep when both values are maps (a value with its own `MarshalJSON` or `MarshalText` is kept whole), and `Capture.Groups` merges into a `$groups` map key by key. A `nil` option counts as unset, so the default still fills it. `DefaultEventProperties` and `DefaultEventOptions` now also apply to `Exception`, `Identify`, `Alias` and `GroupIdentify` events, but they do not set `process_person_profile` on identify-style events (`$identify`, `$create_alias`, `$merge_dangerously`, `$groupidentify`, `$set` and `$set_once`) whose distinct ID the SDK did not generate. Those default to `true` unless the message sets it. `Identify`, `Alias` and `GroupIdentify` gain an `EventProperties` field for the event's own properties, which the defaults fill. The SDK's personless default and `posthogmcp`'s person opt-out are now sent as the `process_person_profile` option. A default, request-context or event option can override the personless default. `posthogmcp.ToolCall` and `posthogmcp.EventContext` gain an `EventOptions` field, and every `posthogmcp` event takes `RequestContext.Options`. `posthogmcp` events take the sanitized request-context properties and options under the call's own, with any client. Minimal `$feature_flag_called` events keep their options. See `docs/migration-v2.md`.
- fc05013: `posthogotel.EnqueueWithContext` adds the active span's `$trace_id` and `$span_id` only when neither the event nor the request context sets either key. In posthog-go 1.37.0 and later 1.x.x releases, each derived ID filled on its own, so an event that set only `$trace_id` got the active span's `$span_id`.
- fc05013: The `otel` bridge is now the `github.com/posthog/posthog-go/otel/v2` module and is released with the core SDK at the same version. Update its import path to `github.com/posthog/posthog-go/otel/v2`.
- fc05013: Capture size limits are now configurable, and generated UUIDs are version 7.
  
  - `Config.MaxBatchBytes` replaces the private 500KB request constant and defaults to `DefaultMaxBatchBytes` (500000, unchanged). `BatchSize` still bounds event count. An event larger than `MaxBatchBytes` is sent alone.
  
  - Analytics events have no per-event size cap by default. In posthog-go 1.x.x an event over 500KB was refused with `ErrMessageTooBig`, although PostHog accepts larger events. Within PostHog's request limits, PostHog now drops an oversized event on its own and reports it per event. The optional `Config.MaxEventBytes` refuses larger events locally, and `NewWithConfig` then rejects a `MaxBatchBytes` below it.
  
  - Event UUIDs and `PostHog-Request-Id` are now UUIDv7, which is time-ordered and matches what capture generates server-side. A caller-supplied `Uuid` is kept, normalized to the lowercase hyphenated form.
  
  - Fixed the SDK reporting version `1.0.0` from any Go test binary, including an application's own. It probed `flag.Lookup("test.v")`, so events captured during a customer's tests were recorded against the wrong `$lib_version`.
- fc05013: Remove `Capture.Library` and `Exception.Library`. Set `$lib` in the event's `Properties` instead, and set `$lib_version` with it: the SDK adds its own version only to its own `$lib`. `posthogmcp` events report `posthog-go-mcp` with the SDK version. See `docs/migration-v2.md`.
- fc05013: `RequestContext.Properties` and `RequestContext.Options` now also apply to `Identify`, `Alias` and `GroupIdentify`, but they do not set `process_person_profile` on identify-style events (`$identify`, `$create_alias`, `$merge_dangerously`, `$groupidentify`, `$set` and `$set_once`) whose distinct ID the SDK did not generate. Those default to `true` unless the message sets it. The context session ID fills `Identify` and `Alias` but never `GroupIdentify`. `GroupIdentify.DistinctId` is now sent, falling back to the request context's distinct ID, then `$<type>_<key>`. An empty or whitespace-only distinct ID is treated as missing.
- fc05013: Capture v1 requires `$session_id` and `$window_id` to be strings. The SDK sends a value whose JSON form is a string, such as a `string` (including `""`), a named string type or a `uuid.UUID`. It drops any other value and logs a warning that names the key and the value's type, never the value. A `nil` value drops without a warning. In posthog-go 1.x.x any value was sent as a property. See `docs/migration-v2.md`.

### Minor Changes

- fc05013: Add `Config.MaxRetryBackoff` to cap how long a single capture retry waits. It bounds the default exponential backoff and clamps a server `Retry-After` to the same value. A custom `Config.RetryAfter` is still used as given. Defaults to `DefaultMaxRetryBackoff` (30s), which was previously a hard-coded constant.
- fc05013: Add `posthogmcpsdk.WithEventOptions`, which sets capture options, such as `process_person_profile`, on `$mcp_tool_call` and its `$exception` through `posthogmcp.ToolCall.EventOptions`. The options override the request context's. A call without a distinct ID is still sent with `process_person_profile` set to `false`, and `BeforeSend` can still change it. A resolver error or panic goes to the error handler, and the call is captured without these options. See `docs/migration-v2.md`.
- fc05013: NewExporter and NewSpanProcessor no longer return an error for an empty or personal (phx_) API key. They log one error and return an exporter or processor that exports nothing, so a missing key never stops the application. An invalid WithHost still returns an error.
- fc05013: `posthogmcpgo` moves to `github.com/posthog/posthog-go/posthogmcpgo/v2` with posthog-go 2.0.0, and adds `posthogmcpgo.WithEventOptions`, which works like `posthogmcpsdk.WithEventOptions`. Its events report `$lib` `posthog-go-mcp` with the SDK version, like the other MCP adapters. See `docs/migration-v2.md`.

### Patch Changes

- fc05013: The error logged when an AI event is over the size limit now names the event, as other capture log lines do. It still never includes the event's content.
- fc05013: Keep empty typed slices (`[]string{}`, `[]bool{}`, `[]int{}`, `[]int64{}`, `[]float64{}`) as `[]` when a `BeforeSend` hook is set. The hook's copy of the message used to send them as `null`.
- fc05013: The error logged when a `BeforeSend` hook panics now names the event and the panic's type. It no longer includes the panic value, which can carry the event data the hook was removing.
- fc05013: Report per-event capture results for event uuids sent in a non-canonical form, such as uppercase or without hyphens. A caller-supplied `Uuid` is now normalized to the lowercase hyphenated form. Previously a `drop` or `retry` result for such an event was silently ignored, because the capture endpoint keys its results by the canonical form.
- fc05013: A 2xx capture response whose `results` is missing, `null` or not an object now fails the whole batch: it is not resent, and each event reaches `Callback.Failure` with a `*CaptureRequestError`, as an unparseable body already did. Before, those events were treated as delivered and no callback fired. `{"results": {}}` is still a valid response.
- fc05013: Capture retries HTTP `404` and `429` like `408` and `500`, `502`, `503`, `504`, with the same backoff and `Retry-After` handling.
- fc05013: Report each copy of a repeated event uuid that capture dropped to `Callback.Failure` as a `*CaptureEventError` with `Result` `drop` and `Details` `duplicate_event_uuid`, instead of giving it the first copy's result.
- fc05013: An invalid event `Uuid` is still replaced with a generated one, and the SDK now logs one warning when it does. The warning names the rule and not the value, because callers can put their own data in the field. An empty `Uuid` is generated without a warning. The same rule now applies to a `Uuid` set in `BeforeSend`. Before, an invalid or empty `Uuid` from the hook was sent as is, and capture rejected the whole batch.
- fc05013: Send a NaN or ±Inf property value, `float32` or `float64`, as `null` and keep the event, as posthog-go 1.36.1 and later do, instead of dropping the event. A struct value that holds one is sent as `null` as a whole. Each event is checked as JSON before it is queued, so a custom `MarshalJSON` that returns invalid JSON fails only its own event instead of the request it is in.
- fc05013: `Config.Validate` rejects a negative `CaptureAIBatchUploadTimeout` or `CaptureAIMaxQueueSize`. Before, a negative timeout meant AI uploads had no timeout, and a negative queue size quietly became the default. Only zero selects the default.
- fc05013: Send `PostHog-Request-Timestamp` and `created_at` with sub-second precision. Whole seconds made PostHog's clock-skew correction move events up to a second later. The batch debug log no longer prints each message.
- fc05013: Default capture retry waits now vary randomly by up to 25% either way, so clients that fail together do not all retry at the same moment.
- fc05013: Fix a data race between `Enqueue` and `Close`, and report capture failures that previously reached no `Callback` as one aggregate log line per batch.
- fc05013: Event `timestamp`, batch `created_at` and the `PostHog-Request-Timestamp` header always carry 3, 6 or 9 fractional-second digits in UTC, for example `2025-01-02T03:04:05.000Z`. Before, Go trimmed trailing zeros, so a whole second had no fraction. Finer precision from your timestamp or the clock is kept.

## 1.44.1

### Patch Changes

- 63617ab: Preserve response-wide computation errors alongside evaluation_failed in direct flag-read events when remote evaluation uses the local poller fallback.

## 1.44.0

### Minor Changes

- 1484754: A `CodeEmail` takes `Cc`, `Bcc` and `Attachments`. `Cc` and `Bcc` are lists of bare addresses, at most 10 each. An `EmailAttachment` is a `Filename` and its `Content` bytes, with an optional `ContentType` and `ContentID` (to show the file inline as `cid:<ContentID>`). An email carries at most 10 attachments and at most 40 MB after Base64 encoding, counting the bodies (the HTML twice without `Text`, since PostHog derives the text from it) and the encoded subject as PostHog does, about 29 MB of files; `Send` checks both before any request and fails with `too_many_attachments` or `message_too_large`. It then hashes each file with SHA-256, asks PostHog which files it lacks, uploads each file PostHog lacks once, straight to PostHog's file storage without the secret key, over https unless `AllowInsecureAppHost` is set and never through a redirect, and sends the email naming each file by its hash. PostHog keeps uploaded files for its retention period, and a file it already has isn't uploaded again, and an upload URL that expired while earlier files uploaded is asked for again. A failed upload fails with `attachment_upload_failed` and the storage's answer, or with `network_error` when storage can't be reached, naming the attachment in `Field`, and no email is sent; a storage 5xx, 429 or `RequestTimeout` and a network error are retried first, honoring storage's `Retry-After` up to 30 seconds; a longer wait comes back in `EmailError.RetryAfter` for the caller to honor. A refusal of the upload names the attachments in `Field` as `Attachments` or `Attachments[i]`. The day's upload quota running out fails with `upload_quota_exceeded`, named `EmailErrorDailyQuotaExceeded`, and isn't retried. An attachment without a `Filename` or `Content` fails with `invalid_attachment` before any request, and no error holds a file's content or an upload URL. Empty lists are left out of the request. A PostHog version that doesn't take `Cc` or `Bcc` yet refuses the send with an error that names the field, instead of sending without it; one without the upload route, or a project that can't send email from code, answers `not_found` on `Attachments` before any upload, and nothing is sent.

## 1.43.0

### Minor Changes

- bf4b209: A `CodeEmail` now takes `Sensitive` and `Tracking`.
  
  `Sensitive` marks an email that carries a login link, a reset token or a code. PostHog keeps a sensitive email's links unchanged, leaves its subject off engagement events and keeps its content out of logs. Without it, a code send takes the setting of the saved template whose key matches its `TemplateKey`, or is sensitive when no template has that key, as before.
  
  `Tracking` says what PostHog tracks for the email: `posthog.EmailTrackingOn()`, `posthog.EmailTrackingOff()`, or `posthog.EmailTrackingWith(posthog.EmailTrackingOptions{...})` to set `Opens`, `Clicks` and `Engagement` on their own. Without it, PostHog counts opens, captures engagement events, and counts clicks only when the email isn't sensitive. Turn clicks on only when the email's links are safe to send through a redirect. Click tracking needs open tracking.
  
  `CaptureEngagement` is deprecated. Use `Tracking` with `EmailTrackingOptions{Engagement: ...}` instead. It still works, but PostHog refuses a send that sets both. The SDK now leaves `capture_engagement` out of the request unless you set it, which PostHog reads the same way.
  
  `Sensitive` and `Tracking` need PostHog's API support, which is rolling out. Until it reaches your region, a send that sets either fails with an `*EmailError`.

## 1.42.4

### Patch Changes

- 1b62fef: Cohort `not_in` now excludes members and matches non-members during local feature flag evaluation.

## 1.42.3

### Patch Changes

- 5f936d6: Fall back to server evaluation for unsupported cohort group types and correctly evaluate supported group types.
- f09dd5c: A /flags result with `failed: true` is no longer reported as a successful disable.

## 1.42.2

### Patch Changes

- f28be34: Identify, group identify, and exception events keep the rest of their properties when a value is NaN or Inf

## 1.42.1

### Patch Changes

- d722122: Stop the legacy `/batch/` sender from sleeping after its last failed attempt, and clamp its `Retry-After` to the same 30s ceiling as analytics v1 capture.
- 57c652f: Relative date filters in local flag evaluation no longer roll past the end of a shorter month. `1m` on March 31 now resolves to February 28.
- dfd5ba3: ReloadFeatureFlags returns ErrClosed after the client is closed instead of panicking

## 1.42.0

### Minor Changes

- 761d995: Add `posthogmcp.WithCaptureErrorMessages(false)`, which keeps a failed MCP tool call's error text out of `$mcp_error_message` and the `$exception` event. Tool errors often repeat their arguments, and only credentials are redacted from them. The failure is still recorded with its error type, and both carry `Tool <name> returned an error` instead. It applies to the manual API and to the `posthogmcpsdk` and `posthogmcpgo` adapters. An `IsError` result's content is still part of `$mcp_response`, so turn response capture off too to keep failure text out entirely.

### Patch Changes

- a528b3f: Aligned `posthogmcpsdk` with the sdk-specs MCP spec. The `get_more_tools` virtual tool now advertises `readOnlyHint`, `idempotentHint`, `destructiveHint` and `openWorldHint` as `false`, since it records data, and no longer sets a title. The injected `context` argument has a shorter description that asks for a few words on why the tool is called, described by role. The injected `llm_model` argument is no longer listed as required. This changes your published tool definitions; if your server is listed in the ChatGPT or Claude directories, those platforms may re-review the updated tools.

## 1.41.1

### Patch Changes

- 17365fe: Suppress local-evaluation definition warnings for client-only flags, including definitions loaded from a shared cache, without changing their evaluation behavior.

## 1.41.0

### Minor Changes

- d4ea159: Add `posthogmcpgo`, MCP analytics for servers built on `github.com/mark3labs/mcp-go`. `posthogmcpgo.Instrument` returns one `server.ServerOption` that captures `$mcp_tool_call` events with the same properties as `posthogmcpsdk`, including the agent's intent from an added `context` argument. Tools whose input schema disallows other properties get no added arguments, so servers using `WithInputSchemaValidation` keep working.

## 1.40.1

### Patch Changes

- 8fef83f: Reworded the descriptions of the injected `conversation_id` and `llm_model` arguments and the `get_more_tools` virtual tool so they describe the field instead of instructing the model. This changes your published tool definitions; if your server is listed in the ChatGPT or Claude directories, those platforms may re-review the updated tools.

## 1.40.0

### Minor Changes

- 03e1647: The new `Client.Emails()` sends transactional email from your Go code and reads each email's delivery status.
  
  **Breaking for custom clients.** A type that implements `Client` itself now needs an `Emails` method.
  
  ```go
  client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
  if err != nil {
  	log.Fatal(err)
  }
  defer client.Close()
  
  result, err := client.Emails().Send(ctx, posthog.CodeEmail{
  	To:          "user@example.com",
  	DistinctID:  "user_123",
  	TemplateKey: "password-reset",
  	Subject:     "Reset your password",
  	HTML:        renderedHTML,
  })
  if err != nil {
  	log.Fatal(err)
  }
  
  status, err := client.Emails().Get(ctx, result.ID)
  fmt.Println(status.Status) // "delivered", "bounced", ...
  ```
  
  You can also send a template made in PostHog with a `TemplateEmail` and its `TemplateID`.
  
  You need a project secret API key, the kind that starts with `phs_`. Create one under **Project secret API keys** in your project settings. Set its **Transactional email** scope to Write to send emails, or to Read for a key that only reads statuses. Set it as `SecretKey` in `posthog.Config`. Set `AppHost` to your PostHog app URL when you self-host PostHog or send through a reverse proxy. The client also loads feature flags with this key, so give it **Feature flags: Read** too, or it logs an error each time it polls.
  
  PostHog records each email's delivery, opens and clicks on the person with that `DistinctID`. It groups every email with the same `TemplateKey`, so you see their metrics and logs in one place. The SDK retries a request that hits a network error, a rate limit or an outage twice by default. Every send carries an idempotency key, so a retry never sends the email twice. Pass your own `IdempotencyKey`, such as `welcome:user_123`, and your job runner's retries are safe too.
  
  A `CodeEmail` also takes `From`, `ReplyTo` and `CaptureEngagement: posthog.Ptr(false)`. Set `MigratedFrom` in `posthog.Config` to tell PostHog which email provider you moved from. A failed call returns an `*EmailError` with PostHog's `Code` and the HTTP `StatusCode`.
  
  Docs: [Send transactional emails with Go](https://posthog.com/docs/workflows/transactional-emails/go) and the [transactional email overview](https://posthog.com/docs/workflows/transactional-emails).

## 1.39.0

### Minor Changes

- 401e68f: Report flags that local evaluation could not resolve on `EvaluateFlags` snapshots. `FeatureFlagEvaluations.UnresolvedFlags()` maps each such flag to an `UnresolvedFlagReason` (`experience_continuity`, `unsupported_definition`, `unresolved_dependency` or `missing_context`), and `InconclusiveMatchError` and `RequiresServerEvaluationError` carry the reason in a new `Reason` field. When definitions load, log one warning per flag that local evaluation can never resolve (experience continuity, a static cohort, an unknown operator, a malformed value, or a missing or circular flag dependency), and again only when its definition changes.
  
  Behavior changes:
  
  - A condition with a filter that local evaluation can't check and a filter that does not match now resolves locally as no match. Before, such a flag fell back to a remote request, or stayed unresolved with `OnlyEvaluateLocally`.
  - An inactive flag with experience continuity enabled now resolves to `false` locally instead of falling back to a remote request.
  - `$feature_flag_called` events from snapshot reads of these flags report `local_evaluation_inconclusive` instead of `flag_missing`.
  - The load-time warning is logged with `Logger.Warnf`, so it shows without debug logging.

## 1.38.0

### Minor Changes

- 94ff576: Add an optional OpenTelemetry context processor and HTTP middleware for session and person IDs on application spans. Both take the PostHog client and add no IDs when that client is nil, disabled, or closed.

## 1.37.0

### Minor Changes

- 729bcf7: Add an opt-in OpenTelemetry enqueue helper that adds active trace and span IDs to exception events.

## 1.36.2

### Patch Changes

- e8c7d37: Fall back to remote feature flag evaluation for regex syntax and character-class semantics that cannot be evaluated consistently with the flags service, including through negated cohorts.

## 1.36.1

### Patch Changes

- v2 also sends NaN and infinities as null and keeps the event, but re-encodes only an event whose first encoding fails, so other events cost nothing extra (#394). See `docs/migration-v2.md`.

## 1.36.0

### Minor Changes

- d170fc5: Local flag evaluation honors experiment holdouts. A flag whose definition carries `filters.holdout` now resolves a held-out identifier to `holdout-<id>` before its release conditions, matching the server instead of silently bucketing the identifier into a regular variant.

## 1.35.3

### Patch Changes

- 870af8a: Fix local feature flag string and regex operators to stringify explicit null values as "null", matching the flags service. Flag results and variant selection can change for explicit-null properties; missing properties remain inconclusive and eligible for remote evaluation.

## 1.35.2

### Patch Changes

- de638c7: `posthogmcp` now sets `$exception_source: "mcp.tool_call"` on the `$exception` it emits alongside a failed tool call, and strips caller-supplied reserved exception metadata from MCP events.

## 1.35.1

### Patch Changes

- 88d8397: Allow local feature flag evaluation and definition refreshes from an external cache provider without a secret key, with cache-only readers skipping fetch coordination.

## 1.35.0

### Minor Changes

- c203229: The `otel` `SpanProcessor` now adds the PostHog request context from each span's parent `context.Context` (set with `posthog.WithRequestContext` or `posthog.NewRequestContextMiddleware`) to the AI spans it exports: distinct ID, session ID (as `$session_id`) and properties. Attributes already on a span are kept. With `NewRequestContextMiddleware`, request metadata such as `$ip` and `$user_agent` now appears on the AI spans exported to PostHog. The `otel` module now depends on the core module.

## 1.34.0

### Minor Changes

- 3f345cc: `posthogmcpsdk` accepts `WithIntentFallback`, a callback that supplies `$mcp_intent` for tool calls whose agent sent no `context`, with `$mcp_intent_source` of `inferred`. The agent's own `context` still wins.

## 1.33.0

### Minor Changes

- 5da854f: `posthogmcpsdk` can advertise an opt-in `get_more_tools` virtual tool with `WithMissingCapabilityTool`. Calling it sends `$mcp_missing_capability`, with the agent's report as `$mcp_intent`, and the middleware answers the call itself.

## 1.32.0

### Minor Changes

- 4f45cea: `posthogmcp` adds `CaptureMissingCapability`, which sends `$mcp_missing_capability` for an agent's report of a capability the server lacks, with the report as `$mcp_intent`.

## 1.31.0

### Minor Changes

- 83bc15e: `posthogmcpsdk` no longer counts a call naming an unregistered tool, or an `input_required` round, as a `$mcp_tool_call`. It sends `$mcp_unknown_tool` and `$mcp_input_required` instead (go-sdk v1.8 for rounds). A legacy-revision call whose handler keeps asking for input after go-sdk's one re-entry is a failed `$mcp_tool_call` with `$mcp_error_type` `input_required`.

## 1.30.0

### Minor Changes

- fbf6733: `posthogmcp` gains `CaptureUnknownTool` and `CaptureInputRequired` to send `$mcp_unknown_tool` and `$mcp_input_required` from a manual integration. A call that names an unregistered tool, and an `input_required` round the client receives, are not tool calls, so they have their own events.
- cf530d3: `posthogmcpsdk` anchors conversations like the Python and TypeScript SDKs: tools get an optional `conversation_id`
  argument, a call with neither a transport session nor a valid handle gets a new UUIDv7 handle in its result, and an
  echoed handle sets `$mcp_conversation_id` and the `$session_id` derived from it, so a stateless HTTP client's calls
  share one session. Turn it off with `WithConversationID(false)`.
- 0f4d122: `posthogmcpsdk` captures the calling model as `$mcp_llm_model`, from the client's request `_meta` or an injected
  `llm_model` argument, and the HTTP `User-Agent` and `X-Anthropic-Client` headers as `$mcp_client_user_agent` and
  `$mcp_vendor_client`. Turn model capture off with `WithCaptureModel(false)`.
- fbf6733: `posthogmcp.CaptureToolCall` follows two rules of the mcp-analytics spec that it skipped. A call with neither a `SessionID` nor a valid `ConversationID` now gets a new `ses_<UUIDv7>` as `$session_id`, and `distinct_id` falls back to it instead of `"anonymous"` (events stay personless without an explicit `DistinctID`). An `Intent` of `{}`, which a client sends for an empty context, is no intent and is omitted.
- fbf6733: Add `Capture.Library` and `Exception.Library`. When set, the value replaces `posthog-go` as that
  event's `$lib`, while `$lib_version` stays the posthog-go version and every other event keeps
  `posthog-go`. `posthogmcp` uses it, so MCP analytics events now report `$lib` `posthog-go-mcp`.
  Capture v1 mode still reports `posthog-go`, because the server reads `$lib` from the per-request
  `PostHog-Sdk-Info` header there.

### Patch Changes

- a294b7a: Quote semver values in local-evaluation error messages with Go string quoting, so a value containing a quote cannot break the message.

## 1.29.0

### Minor Changes

- af8cf35: Add the `posthogmcpsdk` module: one-line MCP analytics for servers built on the official Go MCP SDK
  (`github.com/modelcontextprotocol/go-sdk`). It captures every `tools/call` as `$mcp_tool_call`, with
  intent from an injected `context` argument, like the Python and TypeScript SDKs.
- 007ae90: `posthogmcp.ToolCall` gains `ConversationID`, `LLMModel`, `LLMModelSource`, `ClientUserAgent` and `VendorClient`.
  The new fields match the events posthog-python captures; `ConversationID` goes beyond its manual `capture_tool_call`
  API, which has no such argument. `ConversationID` is kept only when it is a UUIDv7, lowercased, and it derives
  `$session_id`, which takes precedence over `SessionID`. `ClientUserAgent` and `VendorClient` have credentials redacted. The
  `$exception` event now carries `$exception_level`, which custom properties cannot override, and its exception type
  is always the Go type of `Error`, while `$mcp_error_type` is the explicit `ErrorType`, else that type (such as
  `fs.PathError`), else `Error`. Typed responses with large images keep their text blocks.

## 1.28.1

### Patch Changes

- 2a26150: Fix a panic in local evaluation of a group flag when the group key is a number, such as `Groups{"company": 42}`. `Groups` values are free-form, but local evaluation asserted the key was a `string`, so `GetFeatureFlag`, `GetAllFlags` and `Enqueue` of a `Capture` with `SendFeatureFlags` panicked on the caller's goroutine. A mixed-targeting condition silently skipped a numeric key instead. A numeric key is now bucketed by its JSON form (`42` as `"42"`), as the flags service does. Other non-string keys fall back to the API.

## 1.28.0

### Minor Changes

- eb05349: Add the `posthogmcp` package: framework-independent MCP tool-call analytics with payload sanitization,
  bounded event sizes, identity mapping, and optional exception fan-out.
  
  An explicit `$process_person_profile: false` on an event now survives `DefaultEventProperties`.

## 1.27.1

### Patch Changes

- 158f69f: Fix local cohort matching deciding a flag from a property the caller didn't pass. A cohort entry that can't be evaluated locally (for example, a person property missing from `PersonProperties`) was treated as a non-match. In an `AND` group that made the whole cohort a definite non-match, and with `negation` in an `OR` group it made the cohort a match. Such an entry is now inconclusive, as in the Python and Node SDKs and the sdk-specs local evaluator spec, so the flag falls back to the API unless another entry decides the group.

## 1.27.0

### Minor Changes

- 7a6c4db: Add the experimental `FlagDefinitionCacheProvider` interface and the `Config.FlagDefinitionCacheProvider` option, for sharing local evaluation flag definitions across SDK instances. See [Distributed environments](https://posthog.com/docs/feature-flags/local-evaluation/distributed-environments).

## 1.26.0

### Minor Changes

- 991edf7: Add `Client.Flush` and `Client.FlushWithContext` to send queued events without closing the client. Flush waits for the covered delivery attempts to complete or enter retry backoff, while cancellation stops only the caller's wait. Retryable events remain with the transport for scheduled retries; Flush does not bypass backoff. Delivery failures continue to use the configured retry policy and failure callbacks.
  
  The new methods extend the exported `Client` interface. Custom implementations and mocks of that interface must implement both methods. Existing callers using the SDK constructors can continue using the same client after flushing.

## 1.25.3

### Patch Changes

- 739a26f: Honor the definitions snapshot's `property_matching_version` during local flag evaluation: version 2 uses explicit boolean equality, while missing/1 and unknown versions retain legacy matching. Keep definitions and matching semantics together across reloads, cached 304 responses, group/cohort rules, and flag dependencies. Also preserve JSON-decoded dependency chains in cohort leaves, while requiring server evaluation for dependencies that need a different aggregation context. Same-group dependencies reuse the caller’s group key and properties for local evaluation.

## 1.25.2

### Patch Changes

- 3bc1d1a: Fix local evaluation falling back to the API for `gt`, `gte`, `lt` and `lte` when the operand is stored as a string. The PostHog API stores a numeric comparison operand as a string, and its filters validation requires one, so most flags using these operators hold a string. `interfaceToFloat` had a case for every numeric type and none for `string`, so the operand was not orderable. The error it returned was not an `InconclusiveMatchError`, so the caller did not try other conditions either and fell back to the API for a flag it could have matched locally. A string operand is now parsed with `strconv.ParseFloat`, matching what the Python, Node, Ruby and PHP SDKs already do. A value that is not a finite number, including `"NaN"` and `"Inf"`, stays not orderable.

## 1.25.1

### Patch Changes

- c159621: Fix `not_regex` local flag evaluation erroring on non-string/int property values. The `not_regex` operator used a manual string/int type switch and returned an error for other types, most notably `float64`, which is what JSON numbers deserialize to, so it failed on a numeric property value even though `regex` handled it. `not_regex` now coerces both sides with `valueToString`, mirroring `regex`. An explicit `nil` property value is represented as `null`, matching the feature flags evaluation service rather than Go's default `<nil>` representation.

## 1.25.0

### Minor Changes

- 897a0b4: Add the OpenTelemetry bridge for AI observability as an independently installable nested Go module.

## 1.24.4

### Patch Changes

- c3270b6: Align local feature flag property matching with the flags service, including boolean-array precedence, canonical JSON stringification, and operator-specific case folding.

## 1.24.3

### Patch Changes

- 749f1e8: Fix `exact`/`is_not` local flag evaluation to match case-insensitively and after string coercion, consistent with the other string operators here and the reference SDKs. A plain Go `==` made them case- and type-sensitive, so e.g. `exact "US"` did not match a `"us"` property value and `exact 1` did not match a `"1"` property value.

## 1.24.2

### Patch Changes

- 360bc8d: Align local `is_set` and `is_not_set` evaluation with partial property context.

## 1.24.1

### Patch Changes

- 3d250c5: Return an empty feature flag snapshot without evaluating flags when `FlagKeys` is an explicit empty slice.

## 1.24.0

### Minor Changes

- 150f03e: Fall back to `/flags` when a requested flag is missing from loaded local definitions. This changes the earlier behavior where the key was omitted without a request.

## 1.23.1

### Patch Changes

- ec8f6c0: Normalize event timestamps to the equivalent UTC instant before serializing legacy batch and Capture V1 payloads.

## 1.23.0

### Minor Changes

- 941d9ca: Support the `starts_with`, `not_starts_with`, `ends_with`, and `not_ends_with` property filter operators in feature flag local evaluation. Matching is case-insensitive and mirrors `icontains`, so flags using these operators no longer fall back to remote evaluation.

## 1.22.0

### Minor Changes

- f102f70: Error tracking stack traces now support server-side symbolication. When the running executable's identity can be determined (GNU build id on Linux, LC_UUID on macOS), the default extractor emits frames with raw instruction addresses and client-expanded inline groups, and exceptions carry a `$debug_images` property, so PostHog can re-symbolicate against debug symbols uploaded with `posthog-cli symbol-sets upload` — including exact inline expansion and source context. Without uploaded symbols the runtime-resolved frames are kept as-is, and when the executable can't be identified the frames keep their previous plain shape.

  Requires a PostHog backend with grouped inline frame support (PostHog Cloud, or self-hosted ≥ July 2026). Older backends resolve each group member independently, which duplicates inline expansions when debug symbols are uploaded. To keep the previous plain frames, use a custom `StackTraceExtractor`.

## 1.21.0

### Minor Changes

- 9e9ad63: Send minimal `$feature_flag_called` events when the server enables it. When the `/flags?v=2` response carries `minimalFlagCalledEvents: true` (remote evaluation) or the local-evaluation definitions payload carries `minimal_flag_called_events: true`, and the evaluated flag has `has_experiment: false`, the event keeps only a strict allowlist of evaluation properties (`$feature_flag`, `$feature_flag_response`, `$feature_flag_has_experiment`, `$feature_flag_id`, `$feature_flag_version`, `$feature_flag_reason`, `$feature_flag_request_id`, `$feature_flag_evaluated_at`, `$feature_flag_error`, `locally_evaluated`, `$groups`, `$process_person_profile`, `$geoip_disable`, `$is_server`, `$session_id`, `$window_id`, `$device_id`, `$lib`, `$lib_version`) plus static system context (`$os`, `$os_version`, `$os_distro`, `$go_version`); everything else — including `Config.DefaultEventProperties` and the snapshot path's `$feature/<key>` and `$feature_flag_payload` — is stripped. Any missing signal (gate absent, `has_experiment` unknown, experiment-linked flag, legacy response shapes) keeps today's full event shape. The gate is server-controlled per project; no SDK configuration is added.

## 1.20.0

### Minor Changes

- 3ea8ce6: Error tracking stack frames are now sent in the canonical cross-SDK wire order: the entry point is first and the crash/capture site is last. Previously frames were sent innermost-first. Coordinated rollout: the ingestion pipeline gates on `$lib_version`, so this ships as a minor release.

## 1.19.0

### Minor Changes

- 154fd08: Add a `$feature_flag_has_experiment` boolean property to `$feature_flag_called` events. The value comes from the `has_experiment` field the server reports on flag metadata (`/flags?v=2`) and on local-evaluation flag definitions. The property is only sent when the server explicitly reported `has_experiment` (true or false); it is omitted when unknown (older deployments, v3 responses, or flags missing from the response).

## 1.18.0

### Minor Changes

- 39c72dc: Drop the newest event instead of blocking when the in-memory queue is full, and make the queue size configurable.

  - `Enqueue` now returns `ErrQueueFull` when the queue is full, dropping the newest message rather than blocking the caller until space frees up. This matches posthog-python and posthog-rs. The drop is reported only through the returned error, not through `Callback.Failure`, so it stays cheap and off the callback goroutines under sustained overload. **Backfill/bulk callers**: check the error returned by `Enqueue` for `ErrQueueFull` and throttle or retry (or raise `MaxQueueSize`); otherwise events that overflow the queue are dropped, not delayed.
  - Add `Config.MaxQueueSize` (default `DefaultMaxQueueSize` = 10000) to control the in-memory message queue capacity independently of `BatchSize`. It is clamped up to `BatchSize` so the queue always holds at least one full batch. This replaces the previous hardcoded `BatchSize * 10` sizing.
  - Change the default `BatchSize` (`DefaultBatchSize`) from 250 to 100, aligning with posthog-python, posthog-node, and posthog-rs. Callers that set `BatchSize` explicitly are unaffected.

## 1.17.5

### Patch Changes

- fe66557: Change the default capture delivery budget from 10 attempts to 4 (`DefaultMaxAttempts`) when `Config.MaxRetries` is unset, aligning with the cross-SDK Capture V1 parity standard (posthog-rs uses the same envelope). This affects **both** the v0 (`/batch/`) and v1 send paths, since they share the attempt budget. Callers that set `MaxRetries` explicitly are unaffected.
- 3d8404a: Unify the capture retry backoff ceiling at 30s. `DefaultBackoff`'s cap changes from 10s to 30s (default only — override via `Config.RetryAfter`), and the Capture V1 send now clamps a server `Retry-After` to the same 30s so a hostile or buggy header cannot park a batch goroutine. `Retry-After` still acts as a minimum; the configured backoff is never truncated. This aligns the default retry behavior with posthog-rs and posthog-python.

## 1.17.4

### Patch Changes

- 25e43f8: Stop duplicating `distinct_id` inside `/flags` person properties.

## 1.17.3

### Patch Changes

- dafed74: Retry remote feature flag requests after transient 502 and 504 responses.

## 1.17.2

### Patch Changes

- d98ef79: Retry feature flag requests after transient network errors only. The feature flag request retry count defaults to 1 and can be set to 0 to disable retries.

## 1.17.1

### Patch Changes

- 651b303: Preserve caller-provided system context values when building capture v1 event properties.
- e0eb8bd: Send capture batches uncompressed when request-body compression fails instead of failing the batch.
- 71f5c2e: Expose capture default properties to BeforeSend hooks before serialization.

## 1.17.0

### Minor Changes

- ff0e74b: Enrich capture-v1 failure reporting with typed errors and verbose result logging. When `CaptureMode` is `CaptureModeAnalyticsV1`, `Callback.Failure` now receives either a `*CaptureEventError` (a single event the server dropped, or one still asking to retry once attempts are exhausted — exposing `EventUUID`, `Result`, `Details`, and `Exhausted`) or a `*CaptureRequestError` (a whole request that failed on a non-2xx status, transport error, or malformed body — exposing `StatusCode`, `Code`, `Description`, and unwrapping to the underlying error). Inspect them with `errors.As`. Additionally, with `Verbose: true` the SDK logs one debug line per 2xx response summarizing the per-event directive counts (ok/warning/drop/retry/other) so partial-submission outcomes are easy to debug. The legacy path and its callback errors are unchanged.
- ff0e74b: Add opt-in capture-v1 support via a new `Config.CaptureMode` option. It defaults to `CaptureModeLegacy` (the existing `POST /batch/` endpoint), so upgrading is transparent and requires no code changes. Set `CaptureMode: posthog.CaptureModeAnalyticsV1` to send events to `POST /i/v1/analytics/events` instead, which uses Bearer auth, per-event delivery results, and partial retry (only the events the server asks to retry are re-sent). For v1, the `Callback` interface is unchanged but outcomes become per-event: a `drop` result fails an individual event (and can fire `Failure` on an HTTP 200), `warning` counts as success, and a uuid missing from the results is silently dropped. All other configuration (host, API key, `Callback`, `Logger`, `MaxRetries`, `Compression`) is reused across both modes.
- ff0e74b: Add zstd, deflate, and brotli compression for the capture-v1 path, alongside the existing gzip. Select one via `Config.Compression` (`CompressionZstd`, `CompressionDeflate`, `CompressionBrotli`) and the SDK sets the matching `Content-Encoding` header (`zstd`, `deflate`, `br`). These three codecs require `CaptureMode: posthog.CaptureModeAnalyticsV1` — the legacy `POST /batch/` endpoint only understands gzip, so configuring them with `CaptureModeLegacy` returns a validation error. `CompressionGzip` and `CompressionNone` continue to work on both capture modes. All codecs use pure-Go libraries (stdlib `compress/zlib`, `github.com/klauspost/compress/zstd`, `github.com/andybalholm/brotli`), so `CGO_ENABLED=0` builds are unaffected.

## 1.16.2

### Patch Changes

- 76de226: Dedupe `$feature_flag_called` events by feature flag response value.

## 1.16.1

### Patch Changes

- 922cfff: Validate user-supplied event UUIDs before sending and generate a fallback UUID when invalid.

## 1.16.0

### Minor Changes

- 1068ec9: Add a BeforeSend hook for modifying or dropping messages before they are sent.

## 1.15.1

### Patch Changes

- 52b7373: Stop sending ignored top-level capture fields and rely on canonical event properties.

## 1.15.0

### Minor Changes

- 64ad172: Support the `early_exit` flag filter in local evaluation. When a flag's `filters.early_exit` is `true` and a condition group's property filters match (or there are none) but the rollout percentage excludes the user, evaluation now stops and returns `false` immediately instead of falling through to later groups. Mirrors the server-side (Rust) evaluation engine. A property-filter mismatch still falls through as before, and behaviour is unchanged when `early_exit` is unset or `false`.

### Minor Changes

- Support the `early_exit` option on feature flag filters during local evaluation. When a flag has `filters.early_exit` set to `true` and a condition group matches its property filters (or has none) but the rollout percentage excludes the user, local evaluation now returns a definitive disabled result immediately instead of falling through to later condition groups, mirroring the server-side evaluation engine. Property-filter mismatches continue to fall through as before, and behaviour is unchanged when `early_exit` is absent or `false`.

## 1.14.0

### Minor Changes

- 554c99a: Add a configurable `$is_server` event property (default `true`) so PostHog can identify server-side events. Set `IsServer: false` when using posthog-go as a client/CLI so the device OS is attributed normally.

## 1.13.2

### Patch Changes

- df2ae97: Capture with `SendFeatureFlags(true)` now prefers local evaluation when flag definitions are loaded, falling back to a remote `/flags` request only for flags that can't be computed locally. `OnlyEvaluateLocally` remains strictly local with no remote fallback.

  Captured events now exclude flags that evaluate to `false` from `$active_feature_flags` (they are still attached as `$feature/<key>=false`), matching the other PostHog SDKs.

## 1.13.1

### Patch Changes

- 541b82f: Include group context in the `$feature_flag_called` LRU dedupe key so group-scoped flags fire a separate event for each group a user is evaluated under, instead of being dedup-ed against the first group context the same `(distinct_id, flag, device_id)` was seen under.

## 1.13.0

### Minor Changes

- dec8ade: Add opt-in panic capture for request context middleware.
- dec8ade: Add server-side request context helpers for net/http capture and exception events, plus `EvaluateFlagsWithContext` for using request-scoped distinct IDs during flag evaluation. Request-context flag evaluation does not generate personless IDs.

## 1.12.6

### Patch Changes

- 9289d53: Reject semver values with leading zeros in local flag evaluation. Per semver 2.0.0 §2, numeric identifiers must not include leading zeros — values like `1.07.3` are not valid semver and should not match targeting conditions. Both override values and flag values are now validated; invalid inputs surface an `InconclusiveMatchError` so the condition does not match.

## 1.12.5

### Patch Changes

- 6d243a6: Return ErrSDKDisabled from no-op clients when the project API key is missing, return ErrNoPersonalAPIKey before making requests for Personal API key dependent methods when no Personal API key is configured, and return ErrNoDistinctID from EvaluateFlags when distinct_id is missing.

### New Features

- **`EvaluateFlags`**: New method on `Client` that returns a `FeatureFlagEvaluations` snapshot for a user using a single `/flags` request. The snapshot powers any number of `IsEnabled` / `GetFlag` / `GetFlagPayload` checks, fires deduped `$feature_flag_called` events with full v4 metadata (id, version, reason, request_id), and can be attached to a `Capture` event via the new `Capture.Flags` field to populate `$feature/<key>` and `$active_feature_flags` without another network call.
- **`Capture.Flags`**: New optional field on `Capture` that accepts a `*FeatureFlagEvaluations` snapshot. Takes precedence over `SendFeatureFlags`, avoids a hidden `/flags` request per event, and lets caller-supplied `Properties` override the auto-generated `$feature/<key>` values on conflict.

### Internal

- Refactored the `$feature_flag_called` dedup logic into a shared helper so the existing single-flag path and the new snapshot path use identical semantics against the same per-distinct_id LRU cache.
- `$feature_flag_called` events from the snapshot path combine response-level errors (`errors_while_computing_flags`, `quota_limited`) with per-flag errors (`flag_missing`) comma-joined in `$feature_flag_error`, matching the granularity of the legacy single-flag path.

## 1.12.4 - 2026-04-30

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.12.3...v1.12.4)

## 1.12.3 - 2026-04-21

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/1.12.2...1.12.3)

## 1.12.2 - 2026-04-20

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/1.12.1...1.12.2)

## 1.12.1 - 2026-04-20

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.12.0...v1.12.1)

## 1.12.0 - 2026-04-20

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.11.3...v1.12.0)

## 1.11.3 - 2026-04-14

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.11.2...v1.11.3)

- Added `locally_evaluated` property to `$feature_flag_called` events, indicating whether the flag was evaluated locally or via the remote `/flags` endpoint.

## 1.11.2 - 2026-03-26

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.11.1...v1.11.2)

## 1.11.1 - 2026-03-11

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.11.0...v1.11.1)

## 1.10.0 - 2026-02-04

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.9.1...v1.10.0)

### New Features

- **`GetFeatureFlagResult`**: New method that returns both the flag value and payload in a single call, while properly tracking feature flag usage via `$feature_flag_called` events.

### Deprecations

- **`GetFeatureFlagPayload`**: Deprecated in favor of `GetFeatureFlagResult`. The new method provides better tracking and a more convenient API.

### Migration Guide

```go
// Before (two calls, no event tracking for payload-only):
flag, _ := client.GetFeatureFlag(payload)
payloadStr, _ := client.GetFeatureFlagPayload(payload)

// After (single call, always tracks):
result, err := client.GetFeatureFlagResult(payload)
if err != nil { /* handle */ }
if result.Enabled {
    var config MyConfig
    result.GetPayloadAs(&config)
}
```

**Note**: `GetFeatureFlagResult` returns `nil, error` when a flag doesn't exist (rather than a result with `Enabled: false`). Check for errors to distinguish between a disabled flag and a missing flag:

```go
result, err := client.GetFeatureFlagResult(payload)
if errors.Is(err, posthog.ErrFlagNotFound) {
    // Flag doesn't exist - use default behavior
}
if err != nil {
    // Other error (e.g., network issue)
}
if result.Enabled {
    // Flag exists and is enabled
} else {
    // Flag exists but is disabled
}
```

## 1.9.1 - 2026-01-21

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.9.0...v1.9.1)

## 1.9.0 - 2026-01-13

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.8.2...v1.9.0)

## 1.8.2

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.8.1...v1.8.2)

## 1.8.1

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.8.0...v1.8.1)

## 1.8.0

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.7.0...v1.8.0)

# 1.7.0

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.13...v1.7.0)

## 1.6.13

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.12...v1.6.13)

## 1.6.12

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.11...v1.6.12)

## 1.6.11

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.10...v1.6.11)

## 1.6.10

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.9...v1.6.10)

## 1.6.9

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.8...v1.6.9)

## 1.6.8

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.7...v1.6.8)

## 1.6.7

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.6...v1.6.7)

## 1.6.6

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.5...v1.6.6)

## 1.6.5

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.4...v1.6.5)

## 1.6.4

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.3...v1.6.4)

## 1.6.3

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.2...v1.6.3)

## 1.6.2

- Fix: Pass project API key in remote_config requests
- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.1...v1.6.2)

## 1.6.1

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.6.0...v1.6.1)

## 1.5.15

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.14...v1.5.15)

## 1.5.14

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.13...v1.5.14)

## 1.5.13

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.12...v1.5.13)

## 1.5.12

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.11...v1.5.12)

## 1.5.11

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.10...v1.5.11)

## 1.5.10

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.9...v1.5.10)

## 1.5.9

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.8...v1.5.9)

## 1.5.8

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.7...v1.5.8)

## 1.5.7

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.6...v1.5.7)

## 1.5.6

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.5...v1.5.6)

## 1.5.5

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.4...v1.5.5)

## 1.5.4

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.3...v1.5.4)

## 1.5.3

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.2...v1.5.3)

## 1.5.2

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.1...v1.5.2)

## 1.5.1

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.5.0...v1.5.1)

## 1.4.10

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.9...v1.4.10)

## 1.4.9

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.8...v1.4.9)

## 1.4.8

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.7...v1.4.8)

## 1.4.7

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.6...v1.4.7)

## 1.4.6

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.5...v1.4.6)

## 1.4.5

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.4...v1.4.5)

## 1.4.4

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.3...v1.4.4)

## 1.4.3

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.2...v1.4.3)

## 1.4.2

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.1...v1.4.2)

## 1.4.1

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.4.0...v1.4.1)

## 1.4.0

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.3.3...v1.4.0)

## 1.3.3

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.3.2...v1.3.3)

## 1.3.2

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.3.1...v1.3.2)

## 1.3.1

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.3.0...v1.3.1)

## 1.2.24

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.23...v1.2.24)

## 1.2.23

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.22...v1.2.23)

## 1.2.22

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.21...v1.2.22)

## 1.2.21

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.20...v1.2.21)

## 1.2.20

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.19...v1.2.20)

## 1.2.19

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.18...v1.2.19)

## 1.2.18

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.17...v1.2.18)

## 1.2.17

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.16...v1.2.17)

## 1.2.16

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.15...v1.2.16)

## 1.2.15

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.14...v1.2.15)

## 1.2.14

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.13...v1.2.14)

## 1.2.13

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v1.2.12...v1.2.13)

## 1.2.12

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.12)

## 1.2.11

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.11)

## 1.2.10

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.10)

## 1.2.9

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.9)

## 1.2.8

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.8)

## 1.2.7

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.7)

## 1.2.6

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.6)

## 1.2.5

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.5)

## 1.2.4

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.4)

## 1.2.3

- [Full Changelog](https://github.com/PostHog/posthog-go/compare/v...v1.2.3)

# Changelog

## 1.2.2 - 2024-08-08

1. Adds logging to error responses from the PostHog API so that users can see how a call failed (e.g. rate limiting) from the SDK itself.
2. Better string formatting in `poller.Errorf`

## 1.2.1 - 2024-08-07

1. The client will fall back to the `/decide` endpoint when evaluating feature flags if the user does not wish to provide a PersonalApiKey. This fixes an issue where users were unable to use this SDK without providing a PersonalApiKey. This fallback will make feature flag usage less performant, but will save users money by not making them pay for public API access.

## 1.2.0 - 2022-08-15

Breaking changes:

1. Minimum PostHog version requirement: 1.38
2. Local Evaluation added to IsFeatureEnabled and GetFeatureFlag. These functions now accept person and group properties arguments. The arguments will be used to locally evaluate relevant feature flags.
3. Feature flag functions take a payload called `FeatureFlagPayload` when a key is require and `FeatureFlagPayloadNoKey` when a key is not required. The payload will handle defaults for all unspecified arguments automatically.
4. Feature Flag defaults have been removed. If the flag fails for any reason, nil will be returned.
5. GetAllFlags argument added. This function returns all flags related to the id.
