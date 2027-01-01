# PostHog MCP analytics for the official Go MCP SDK

`posthogmcpsdk` captures PostHog MCP analytics for servers built with
[`github.com/modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).
Every `tools/call` that reaches a final outcome becomes a `$mcp_tool_call`
event, the same event the Python and TypeScript SDKs send. Calls that do not
get their own events, described below.

```go
client, err := posthog.New("phc_project_api_key")
if err != nil {
    log.Fatal(err)
}
defer client.Close()

server := mcp.NewServer(&mcp.Implementation{Name: "weather-server", Version: "1.0.0"}, nil)
posthogmcpsdk.Instrument(server, posthogmcp.New(client), posthogmcpsdk.WithServerInfo("weather-server", "1.0.0"))
```

## What is captured

- The tool name, duration, and whether the call failed. A tool that returns an
  error, or a result with `IsError` set, is a failure, and its text becomes the
  error message and a `$exception` event.
- The request as `$mcp_parameters`, in the JSON-RPC shape
  `{"request": {"method": "tools/call", "params": {"name": ..., "arguments": ...}}}`,
  and the result as `$mcp_response`. Credentials and binary content are
  redacted. Turn either off with `WithCaptureParameters(false)` or
  `WithCaptureResponses(false)`. Neither covers the error text of a failed
  call, which tool errors often build from the arguments. To keep it out too,
  create the recorder with `posthogmcp.New(client,
  posthogmcp.WithCaptureErrorMessages(false))`: failures are still recorded,
  with their error type, as `Tool <name> returned an error`.
  The text of an `IsError` result, including the ones go-sdk builds from a typed handler's error or a failed validation, is also part of `$mcp_response`, so
  turn responses off as well.
- The size of the result as `$mcp_response_bytes`: the UTF-8 bytes of its
  `content` and `structuredContent` as JSON, before redaction and truncation,
  and without the conversation handle. A call that ends in an error instead of a
  result has no size. With `WithCaptureResponses(false)` the size is still sent,
  rounded up to the next multiple of 1,024 bytes. Remove the property in the
  client's `BeforeSend` to keep it out. That removes the number, not the work of
  measuring it.
- The session as `$session_id`, always set, and what chose it as
  `$mcp_session_source`. A client conversation id, described below, comes
  first, then a conversation handle. Next, a transport session ID (streamable HTTP) becomes
  `ses_` plus a hash every PostHog MCP SDK computes the same way, so one
  session served from several languages groups together; a PostHog session
  token another SDK issued gives its session unchanged. On a one-client
  connection (stdio, in-memory), the adapter generates `ses_<UUIDv7>` per
  go-sdk session and starts a new one when a call arrives 30 minutes or more
  after the last call in that session ended. A stateless HTTP request with
  neither gets its own.
- The client name and version, and the protocol version: from the request's
  own `_meta` first, then the `MCP-Protocol-Version` header and a replayed
  PostHog session token, then `initialize`. On HTTP, also the
  `User-Agent` and `X-Anthropic-Client` headers, which tell apart the
  products of one vendor that share a client name.
- The tool's description and `_meta.category`, read from `tools/list`.
- The capabilities the request declares in `_meta` under
  `io.modelcontextprotocol/clientCapabilities`, which a 2026-07-28 client
  sends on every request, as `$mcp_client_capabilities`: a sorted array of
  the declared capability names, such as `["elicitation", "elicitation.form",
  "sampling"]`, and `[]` when it declares none. Only names are kept, never
  values. A request without the key gets no property; it is read from each
  request alone, never the session's `initialize`, and never sent on the
  `$exception`. go-sdk serves 2026-07-28 from v1.8, over stateless
  streamable HTTP, stdio, and in-memory transports.
- The agent's intent, from the `context` argument described below.
- The model that made the call, from the client's request `_meta`
  (`io.modelcontextprotocol/aiInvocation` or `x-codex-turn-metadata`) when it
  names one, else from the `llm_model` argument described below.

Use `WithIdentity` to attach a distinct ID, groups, and person properties
(the resolver runs before every tool handler, so keep it fast),
`WithProperties` to add event properties, and `WithEventOptions` to set capture
options, such as turning off person processing:

```go
posthogmcpsdk.Instrument(server, analytics,
	posthogmcpsdk.WithEventOptions(func(
		context.Context, *mcp.CallToolRequest, *mcp.CallToolResult, error,
	) (posthog.Options, error) {
		return posthog.NewOptions().Set("process_person_profile", false), nil
	}),
)
```

These options override a `posthog.RequestContext`'s options. A call without a
distinct ID is sent with `process_person_profile` set to `false`, though a
`BeforeSend` hook on the client can still change it. A resolver error or panic
goes to `WithErrorHandler`, and the call is captured without these options.

## Calls that are not tool calls

Some `tools/call` requests are not counted as `$mcp_tool_call`, since counting
them would put tools that do not exist, calls that have not finished, or
reports to the virtual tool in the per-tool views. Each gets its own event, with the client, server, and session
properties of a tool call, and no `$exception`.

- **`$mcp_unknown_tool`** for a call naming a tool the server has not
  registered, with the requested name as `$mcp_tool_name`, redacted as free
  text. It carries `$mcp_conversation_id` when the agent sent a valid handle,
  and never mints one. A call naming no tool, or only whitespace, sends
  nothing. A tool is unregistered when go-sdk answers the call with its
  unknown tool error, so a tool added or removed since the last listing is
  classified correctly. Invalid arguments for a registered tool are a failed
  call.
- **`$mcp_input_required`** for each `input_required` round a client of the
  2026-07-28 revision receives (go-sdk v1.8.0 and later), described under
  "Tools that ask for input". A round never carries a conversation handle, so
  `$mcp_conversation_id` is set only for a handle the agent sent.

- **`$mcp_missing_capability`** for a call to the opt-in virtual tool, described
  under "Reporting a missing capability".

`WithProperties` and `WithEventOptions` apply to `$mcp_tool_call`, its
`$exception`, and `$mcp_input_required`. `WithIdentity` applies to all of these
events.

## Tools that ask for input

A tool can answer a call by asking the user for input, such as an approval or a
form. The client asks the user, then retries the call with the answers. The
round that asks is not a tool call, so tool-call counts stay the same whether or
not a tool asks first.

| Event | Sent for | Properties |
| --- | --- | --- |
| `$mcp_input_required` | Each round | `$mcp_tool_name`; the round's `$mcp_duration_ms`; `$mcp_parameters`, as on the tool call; `$mcp_input_request_methods`, the method of each request ordered by request id; and `$mcp_input_requests`, the requests under their ids |
| `$mcp_tool_call` | The retry that ends the call | `$mcp_input_responses`, what the user chose for each request, such as `{"confirm": {"action": "accept"}}` |

A retry that asks again is another `$mcp_input_required`, with the choices for
the round before it.

- **What a round asks.** `$mcp_input_requests` holds at most 100 requests. An
  `elicitation/create` request keeps its `method` and `params`, without `_meta`,
  `task`, or the `default` values a form comes pre-filled with. Any other request,
  such as a sampling prompt, keeps only its `method`. Credentials are redacted as
  in `$mcp_response`. The `message` also has emails, phone numbers, card numbers
  and IP addresses removed, because a server often writes the user's details into
  its question, and is cut to 2,048 characters. With
  `WithCaptureResponses(false)`, an elicitation keeps only its `method` and `mode`.
- **Ids and methods** are cut to 256 characters after tokens, known credential
  formats, and URL passwords are redacted.
- **What the user chose.** `$mcp_input_responses` keeps only an elicitation's
  `action` (`accept`, `decline` or `cancel`), and any other answer is `{}`. What
  the user typed, the client's roots, and sampled messages are never captured. Neither is `requestState`.
- **Rounds that cannot be read** send nothing, and the error handler gets the
  error. A round with only a request state, which go-sdk v1.9.0 allows, sends `[]`
  and `{}`.
- **Clients on an earlier revision** never receive the round. go-sdk asks them
  itself and the middleware sees one call. If go-sdk cannot get the answer, or
  the handler keeps asking, that call is a failed `$mcp_tool_call` with
  `$mcp_error_type` of `input_required`.

## The context argument

Intent is what MCP analytics clusters and reports on, so the middleware adds a
required `context` string to every tool's input schema in `tools/list`, asking
the agent to say in a sentence why it is calling the tool. That text is
captured as `$mcp_intent`, with personal data redacted.

The argument is removed before the tool's handler and input validation see
the call, so tools registered with `mcp.AddTool`, whose inferred schemas
reject unknown properties, keep working. Tools that declare their own
`context` argument keep it, and its value is still captured as the intent.
Schemas built from `$ref`, `allOf`, `anyOf`, or `oneOf` are not changed.

Turn it off with `WithContextParameter(false)`.

## Inferring intent when the agent sends none

A client that ignores the schema hint, such as a script or an in-house agent,
sends no `context`, and its calls have no intent. `WithIntentFallback` supplies
one for those calls:

```go
posthogmcpsdk.Instrument(server, analytics,
	posthogmcpsdk.WithIntentFallback(func(_ context.Context, req *mcp.CallToolRequest) (string, error) {
		var arguments struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &arguments)
		if req.Params.Name == "search_docs" && arguments.Query != "" {
			return "Searching the docs for " + arguments.Query, nil
		}
		return "", nil
	}),
)
```

The result is captured as `$mcp_intent` with `$mcp_intent_source` of
`"inferred"`, redacted like the agent's own text. A fallback that returns the
same text for every call of a tool gives intent analysis nothing to cluster, so
return an empty string when the call tells you nothing.

The agent's `context` always wins, and the fallback is not called then. A blank `context`, or `{}`, is no context. An
empty result, or an error or panic, leaves the call without an intent, and the
error goes to `WithErrorHandler`. The callback receives the request as the
client sent it, with any `context`, `llm_model`, or `conversation_id` the agent
filled in still present, and the request's context, which a cancelled client
cancels. Calls run concurrently, so it must be safe for concurrent use.

The adapter infers nothing itself. The callback runs on the tool call's
response path, so keep it fast and cache anything it computes with a model. It
applies to `$mcp_tool_call` only.

## The llm_model argument

MCP has no standard way for a client to say which model is calling, so the
middleware also adds an optional `llm_model` string, asking the agent for its
exact model identifier or `"unknown"`. It is handled like `context`: removed
before the handler and validation, kept by tools that declare their own, and
left off `$mcp_parameters`. A model named in the client's `_meta` wins over it.
Turn both sources off with `WithCaptureModel(false)`.

The middleware learns each tool's schema from `tools/list` and forgets it
when the server sends `notifications/tools/list_changed`, so a tool registered
again with a different schema is handled by the new one. go-sdk sends that
notification about 10ms after the change, so calls in that window still use
the old schema. It notifies only connected sessions, so a tool added or
replaced while no session is connected, as on a stateless server, is
recognized within ten seconds, when the middleware lists tools again.

## Conversation anchoring

A stateless HTTP request carries no session unless the client sends an
`Mcp-Session-Id`, so without help every call of one agent conversation lands
in its own `$session_id`. The session ID a stateless go-sdk server assigns a
request that sends none is new on every request, so it does not count. The
middleware adds an optional `conversation_id` string to every tool's input
schema. When a call arrives with neither a transport session nor a valid
handle, it gives the result a new UUIDv7 handle, and the agent passes it back
on later calls. When the result is one text block holding a JSON object, such
as a typed tool's output, the handle is added to that object as a
`"conversation_id"` key, and the rest of the text stays byte for byte: some
clients, such as Gemini, read only one text block. Any other result, including
an object with its own `conversation_id`, gets the handle as a final text
block, `{"conversation_id":"<handle>"}`.
Tools whose output schema is a plain object (`"type": "object"`, without
`$ref`, `allOf`, `anyOf`, or `oneOf`) also get an optional `_mcp_instructions`
property. When a call has a handle, new or echoed, their result carries it
there too, unless the tool set `_mcp_instructions` itself.

A handle the agent sends is used only if it is a UUIDv7. It becomes
`$mcp_conversation_id`, on the `$exception` of a failed call too, and
`$session_id` is derived from it the way every PostHog MCP SDK derives it, so
replicas and servers in other languages agree. A handle wins over a transport
session. A new handle the result cannot carry, as on a protocol error, is not
recorded. `$mcp_response` is the result the tool returned, without the
handle the middleware adds to it.

Like `context`, the argument is removed before the handler and validation
and left off `$mcp_parameters`, tools that declare their own `conversation_id`
keep it, and schemas built from `$ref`, `allOf`, `anyOf`, or `oneOf` are not
changed. Turn it off with `WithConversationID(false)`.

## Client conversation ids

Some clients name the conversation themselves in each `tools/call`'s `_meta`:
ChatGPT and other `openai-mcp/` clients as `openai/session`, Codex as
`sessionId`, VS Code as `vscode.conversationId`, Claude.ai and Claude Code as
`com.anthropic/session`, and Cursor as `gen_ai.conversation.id`. The adapter reads each key only from the client that
defines it, recognized by its `User-Agent` or client name, and derives
`$session_id` from it with `$mcp_session_source` `client_metadata`, whether or
not anchoring is on. It outranks a handle and a transport session, and such a
call has no `$mcp_conversation_id`. The id itself is never sent. ChatGPT sends
its id on every call, so its `tools/list` has no `conversation_id` argument
or `_mcp_instructions` output property, and its calls are minted no handle. Over legacy stateless HTTP, go-sdk keeps no
client name, so the clients other than ChatGPT are recognized there by
`User-Agent`, unless the request's `_meta` carries `clientInfo` or a replayed
session token carries the client name.

## Custom events

The handler's context carries the call's session and identity as a
`posthog.RequestContext`. Capture with `posthog.EnqueueWithContext(ctx, client,
message)` inside a tool, or in work it starts with that context, and the event
gets the call's `$session_id`, `$mcp_session_source`, and the identity
`WithIdentity` resolved, even while other clients' calls run. A call minted a
new handle carries the handle's session, which its own event uses only if the
result delivers the handle.

## Reporting a missing capability

`WithMissingCapabilityTool("")` adds a virtual tool, `get_more_tools` (pass a
name to change it), that agents call when the server lacks a capability they
need. Its required `context` argument is the report, sent as `$mcp_intent` on a
`$mcp_missing_capability` event, with the tool's name as `$mcp_resource_name`.
It gets the `llm_model` and `conversation_id` arguments you enable, and
follows session and conversation handling like any tool. The call goes down
the middleware chain like any other, so authentication and rate limiting
installed inside `Instrument` run first. When go-sdk answers it as an unknown
tool, the middleware replies with a short acknowledgement and sends the event,
so your handlers never see it and it is not a `$mcp_tool_call`. A server that
registers a tool of that name keeps its own, and the virtual tool is not
advertised. It is off by default. A blank name is the default name.

A server that registers no tools of its own must still declare the tools
capability, with `ServerOptions.HasTools` (or `Capabilities.Tools`), or
compliant clients never list tools and never see the virtual one.

Known limits of the listing. A name the server registered and later removed
stays unadvertised until go-sdk sends `list_changed` or the process restarts.
On a load-balanced stateless deployment, the last page may not know about a
collision on an earlier page.

## Middleware order

`Instrument` adds receiving middleware, and sending middleware that watches for
`notifications/tools/list_changed`. Receiving middleware added before it runs
inside the measured duration. Middleware added after it runs outside. To place
the middleware yourself, install both halves of what `NewMiddleware` returns:

```go
middleware := posthogmcpsdk.NewMiddleware(analytics)
server.AddReceivingMiddleware(middleware.Receiving)
server.AddSendingMiddleware(middleware.Sending)
```

## Compatibility and development

The adapter requires go-sdk v1.6.1 or later and Go 1.25, the SDK's minimum. It
is a separate Go module so that the core `posthog-go` module, which supports Go
1.24, does not depend on the MCP SDK. Its `go.mod` replaces `posthog-go` with
the repository root, so it builds against the local core without a workspace.

The module is `github.com/posthog/posthog-go/posthogmcpsdk/v2`. Its public API
uses core types, so its version moves in lockstep with `posthog-go`, major
version included.

Consumers ignore that `replace`, so they build against the `posthog-go`
version this module's `go.mod` requires, and that version must contain
`posthogmcp`. CI also builds and vets the module with the `replace` dropped, so
an adapter change that needs unreleased core API fails there. Until the
required version is tagged, CI skips that check with a warning.

The release workflow sets this module's core requirement to the new shared
release version in the automated version-bump commit. It tags this module as
`posthogmcpsdk/vX.Y.Z` at the same commit as `posthog-go` and `otel/vX.Y.Z`.
Go resolves a nested module's versions from tags prefixed with its directory.
See [RELEASING.md](../RELEASING.md) for the release process.
