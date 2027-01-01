# PostHog MCP analytics for mcp-go

`posthogmcpgo` captures PostHog MCP analytics for servers built with
[`github.com/mark3labs/mcp-go`](https://github.com/mark3labs/mcp-go). Every
`tools/call` to a registered tool becomes a `$mcp_tool_call` event, with the same properties the
[`posthogmcpsdk`](../posthogmcpsdk) adapter and the Python and TypeScript SDKs
send.

```go
client, err := posthog.New("phc_project_api_key")
if err != nil {
    log.Fatal(err)
}
defer client.Close()

s := server.NewMCPServer("weather-server", "1.0.0",
	server.WithToolCapabilities(true),
	posthogmcpgo.Instrument(posthogmcp.New(client), posthogmcpgo.WithServerInfo("weather-server", "1.0.0")),
)
```

`Instrument` returns a `server.ServerOption`, so it goes in the option list
you already pass to `server.NewMCPServer`. It installs three things:

- A tool filter, which adds the analytics arguments to listed tools.
- A tool handler middleware, which removes those arguments before the handler
  sees the call and gives a stateless result a conversation handle.
- Call hooks, which capture each call with the response the client receives.

## Option order

Pass `Instrument` after `server.WithHooks`. `Instrument` adds its hooks to the
server's existing `server.Hooks`, and `WithHooks` replaces the whole set. If
`WithHooks` comes later, your hooks still run and calls are still captured,
but by the middleware, and the error handler receives one error saying so.
The middleware sees neither validator: a call rejected by input validation
sends no event, one rejected by output validation is recorded with the
handler's result, and on stdio, in-process, and SSE the protocol version is
missing.

Servers may share one `server.Hooks`. Each instrumented server captures only
its own calls, and a server without `Instrument` sends nothing.

mcp-go runs tool handler middleware in the order its options are given,
outermost first. Middleware given before `Instrument` sees the analytics
arguments. Middleware given after it sees them removed.

## What is captured

- The tool name, duration, and whether the call failed. A failure is a handler
  that returns an error, or any `IsError` result the client receives. That
  includes the results mcp-go sends when `WithInputSchemaValidation` rejects
  the arguments or `WithOutputSchemaValidation` rejects the tool's structured
  content. The failure's text becomes the error message and a `$exception`
  event. A call to an unknown tool sends no event.
- The request as `$mcp_parameters`, in the JSON-RPC shape
  `{"request": {"method": "tools/call", "params": {"name": ..., "arguments": ...}}}`,
  and the result as `$mcp_response`. Credentials and binary content are
  redacted. Turn either off with `WithCaptureParameters(false)` or
  `WithCaptureResponses(false)`. Neither covers the error text of a failed
  call, which tool errors often build from the arguments. To keep it out too,
  create the recorder with `posthogmcp.New(client,
  posthogmcp.WithCaptureErrorMessages(false))`: failures are still recorded,
  with their error type, as `Tool <name> returned an error`.
  The text of an `IsError` result, including the ones mcp-go sends when schema validation fails, is also part of `$mcp_response`, so
  turn responses off as well.
- The size of the result as `$mcp_response_bytes`: the UTF-8 bytes of its
  `content` and `structuredContent` as JSON, before redaction and truncation,
  and without the conversation handle. A call that ends in an error instead of a
  result has no size. With `WithCaptureResponses(false)` the size is still sent,
  rounded up to the next multiple of 1,024 bytes. Remove the property in the
  client's `BeforeSend` to keep it out. That removes the number, not the work of
  measuring it.
- The session as `$session_id`, always set, and what chose it as
  `$mcp_session_source`. A conversation id the client sends in `_meta` comes
  first: OpenAI's `openai/session` (ChatGPT and other `openai-mcp/` clients),
  Codex's `sessionId`, VS Code's `vscode.conversationId`, Claude's
  `com.anthropic/session`, and Cursor's `gen_ai.conversation.id`, each read
  only from the client that defines it, as
  recognized by its `User-Agent` or client name. The id itself is never sent.
  Otherwise, a `conversation_id` handle the agent echoes, or one the adapter
  mints for a call that has none (see Conversation anchoring), gives
  `$mcp_session_source` `conversation`. Then the transport: on streamable
  HTTP, the `Mcp-Session-Id` becomes `ses_` plus a hash every PostHog MCP SDK
  computes the same way, so replicas and SDKs in other languages agree, and a
  PostHog session token another SDK issued gives its session unchanged.
  mcp-go keeps the `Mcp-Session-Id` a stateless request replays, so a
  stateless server honors it as well. On SSE, the transport's session id is
  hashed the same way. A stateless call with neither a handle nor a transport
  session gets its own `ses_<UUIDv7>`. On a one-client connection (stdio,
  in-process), the adapter generates `ses_<UUIDv7>` per mcp-go session and
  starts a new one when a call arrives 30 minutes or more after the last call
  ended.
- The client name and version, from the request's own `_meta` first, then a
  replayed PostHog session token, then the `initialize` handshake of the
  session that made it.
- The protocol version, from the request's own `_meta` first, then the
  `MCP-Protocol-Version` header, then a replayed PostHog session token. On
  stdio, in-process, and SSE, the version the session negotiated in
  `initialize` is the fallback. Streamable HTTP has no such fallback, so a
  call that carries no version of its own, such as one from a 2025-03-26
  client, has no protocol version.
- On HTTP, the `User-Agent` and `X-Anthropic-Client` headers.
- The tool's description and `_meta.category`, read from the registered tool.
- The capabilities the request declares in `_meta` under
  `io.modelcontextprotocol/clientCapabilities`, which a 2026-07-28 client
  sends on every request, as `$mcp_client_capabilities`: a sorted array of
  the declared capability names, such as `["elicitation", "elicitation.form",
  "sampling"]`, and `[]` when it declares none. Only names are kept, never
  values. A request without the key gets no property; it is read from each
  request alone, never the session's `initialize`, and never sent on the
  `$exception`. mcp-go serves 2026-07-28 from v1.7.
- The agent's intent, from the injected `context` argument described below.
- The model that made the call, from the client's request `_meta`
  (`io.modelcontextprotocol/aiInvocation` or `x-codex-turn-metadata`) when it
  names one, else from the `llm_model` argument described below.

Use `WithIdentity` to attach a distinct ID, groups, and person properties,
`WithProperties` to add event properties, `WithEventOptions` to set capture
options, such as turning off person processing, and `WithErrorHandler` to see
instrumentation failures. Analytics errors and panics never change the MCP
response.

The tool handler's context carries the call's session and identity as a
`posthog.RequestContext`. Capture with `posthog.EnqueueWithContext(ctx, client,
message)` inside a tool, or in work it starts with that context, and the event
gets the call's `$session_id`, `$mcp_session_source`, and the identity
`WithIdentity` resolved, even while other clients' calls run. A call that
minted a handle gives its custom events the handle's session even when the
result never delivers the handle, as on a handler error or output validation:
its own `$mcp_tool_call` then falls back to a generated session.

```go
posthogmcpgo.Instrument(analytics,
	posthogmcpgo.WithEventOptions(func(
		context.Context, mcp.CallToolRequest, *mcp.CallToolResult, error,
	) (posthog.Options, error) {
		return posthog.NewOptions().Set("process_person_profile", false), nil
	}),
)
```

`WithProperties` and `WithEventOptions` apply to `$mcp_tool_call`, its
`$exception`, and `$mcp_input_required`. A call without a distinct ID is sent
with `process_person_profile` set to `false`, though a `BeforeSend` hook on the
client can still change it. A resolver error or panic goes to
`WithErrorHandler`, and the call is captured without these options.

The identity, properties and event options resolvers run from mcp-go's call
hooks, so they
receive the request's context, not the one your tool handler middleware
builds. Put request-scoped values such as the authenticated user on the
context with `server.WithHTTPContextFunc` or `server.WithStdioContextFunc`,
or read them from the request's headers.

A handler that panics without `server.WithRecovery` sends no event, because
mcp-go then reports neither a result nor an error. With `WithRecovery`, the
panic is captured as a failed call.

## The context argument

Intent is what MCP analytics clusters and reports on, so the adapter adds a
required `context` string to every tool's input schema in `tools/list`, asking
the agent to say in a sentence why it is calling the tool. That text is
captured as `$mcp_intent`, with personal data redacted.

The argument is removed before the tool's handler sees the call, from both
`GetArguments` and `BindArguments`. A tool that declares its own `context`
argument keeps it: the adapter does not advertise or remove it, and its value
is the tool's data, captured in `$mcp_parameters` rather than as the intent. A typed
`InputSchema` stays typed and a `RawInputSchema` stays raw, so a tool filter
given after `Instrument` can still read `InputSchema.Properties`.

The adapter changes a schema only when nothing at its root could reject an
extra property. mcp-go's `WithInputSchemaValidation` checks each call against
the registered schema before any middleware runs, so such a schema would
reject the calls an agent builds from the advertised one. The root may hold
`type: "object"`, `properties`, `required`, `additionalProperties: true`, and annotations such as `title`, `description`, `$schema`,
`$id`, `$comment`, `$defs`, `definitions`, `examples`, and `default`. Any other
root keyword leaves the schema unchanged, so calls to that tool carry no
intent. Examples are `additionalProperties: false` (which
`WithStrictInputSchemaDefault` sets on every tool), `unevaluatedProperties`,
`minProperties` (removing the added arguments would leave fewer properties
than it requires), `maxProperties`, `propertyNames`, `patternProperties`,
`not`, `if`, `$ref`, and `allOf`. A schema that may refer back to its root
anywhere is also left unchanged, because a required argument added at the root
would apply to every nested object that refers to it. That is any `$ref` other
than a pointer below the root such as `"#/$defs/item"` (so `"#"`, an anchor, or
a URI that may name the root's `$id`), and any `$dynamicRef` or
`$recursiveRef`.

Task tools, registered with `AddTaskTool`, are listed unchanged and their
calls are not captured, because mcp-go runs no tool handler middleware for
them. A regular tool that supports tasks gets its analytics arguments removed
when called as a task. If mcp-go refuses the call before creating a task, for
example because a tool filter denies the tool, the failure is captured.
Otherwise the call sends no event: mcp-go answers it with the task, and the
adapter does not observe the task's final status.

## The llm_model argument

MCP has no standard way for a client to say which model is calling, so the
adapter also adds a required `llm_model` string, asking the agent for its
exact model identifier or `"unknown"`. It is handled like `context`: removed
before the handler and left off `$mcp_parameters`, while a tool that declares
its own keeps it as the tool's data. A model named in the client's `_meta` wins over it. Turn
both sources off with `WithCaptureModel(false)`.

## Tools that ask for input

From mcp-go v1, a tool can answer a call by asking the user for input, such as an
approval or a form. The client asks the user, then retries the call with the
answers. The round that asks is a `$mcp_input_required` event, not a tool call,
and the retry that ends the call is the one `$mcp_tool_call`.

- The round carries `$mcp_input_request_methods`, `$mcp_input_requests` (what it
  asks), and `$mcp_parameters`. An elicitation's `message` has personal data
  removed, the rest has credentials removed, and the `default` values a form comes
  pre-filled with are dropped. Any other request, such as a sampling prompt, keeps
  only its `method`. With `WithCaptureResponses(false)`, an elicitation keeps only
  its `method` and `mode`.
- The retry carries `$mcp_input_responses`, what the user chose for each request,
  such as `{"confirm": {"action": "accept"}}`. What the user typed, the client's
  roots, sampled messages, and `requestState` are never captured.
- For a client on a revision before 2026-07-28, mcp-go asks the client itself and
  runs the handler again, and the adapter sees one call. If mcp-go cannot get the
  answer, that call fails with `$mcp_error_type` of `input_required`. The adapter
  does not see that failure when a later `WithHooks` replaced its hooks.

Use this with mcp-go v1.0.0 or later: v0.58.0 has no such rounds.

## Conversation anchoring

A stateless streamable HTTP request usually carries no session, so without help every
call of one agent conversation lands in its own `$session_id`. The adapter
adds an optional `conversation_id` string to every tool's input schema. When a
call arrives with neither a transport session nor a valid handle, it gives the
result a new UUIDv7 handle, and the agent passes it back on later calls. When
the result is one text block holding a JSON object, the handle is added to that
object as a `"conversation_id"` key, and the rest of the text stays byte for
byte: some clients, such as Gemini, read only one text block. Any other result,
including an object with its own `conversation_id`, gets the handle as a final
text block, `{"conversation_id":"<handle>"}`.
A handle the agent sends is used only if it is a UUIDv7. It becomes
`$mcp_conversation_id`, and `$session_id` is derived from it the way every
PostHog MCP SDK derives it. A new handle the result cannot carry, as on a
handler error, is not recorded, and `$mcp_response` is the result the tool
returned, without the handle. A round that asks for input carries no new
handle: the retry that ends the call does. A round names a handle the agent
echoed, so it stays in its call's conversation.

A client conversation id outranks a handle, and an echoed handle outranks a
transport session. ChatGPT sends one on every call,
so its `tools/list` has no `conversation_id` argument and its calls are minted
no handle. Leaving it out of the listing needs the hooks `Instrument` adds, so
pass `Instrument` after `server.WithHooks`, as for capture. A handle counts only
if the result the client receives carries it, so one that output validation or
middleware given before `Instrument` drops is not recorded. A call answered
before the handler runs, by input validation or by such middleware, gets no
handle: that result is not the adapter's to change. Like `context`, the argument is removed before the handler, and
tools that declare their own `conversation_id` keep it. Unlike
`posthogmcpsdk`, the adapter does not mirror the handle into
`structuredContent`. Turn anchoring off with `WithConversationID(false)`.

## Not yet supported

`posthogmcpsdk` also sends `$mcp_unknown_tool` and `$mcp_missing_capability`
events and accepts an intent fallback. This adapter does not do these yet.

## Compatibility and development

The adapter is tested against mcp-go v0.58.0 and requires Go 1.25.5, mcp-go's
minimum. The tests for tools that ask for input run on mcp-go v1.7.0. It is a
separate Go module so that the core `posthog-go` module does not depend on mcp-go. Its `go.mod` replaces `posthog-go` and `posthogmcpsdk`
with their directories in this repository. `posthogmcpsdk` is a test-only
dependency, used to check that both adapters send the same properties.
