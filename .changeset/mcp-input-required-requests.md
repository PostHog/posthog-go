---
"posthog-go": minor
---

posthogmcp: record what an `input_required` round asks and what the user chose. `$mcp_input_required` now carries `$mcp_parameters` and `$mcp_input_requests`: each elicitation, with personal data removed from its message and pre-filled form values dropped, and only the method of any other request. The event a retry produces carries `$mcp_input_responses`, which keeps only each answer's `accept`, `decline` or `cancel`. `InputRequired` takes `InputRequests`, `InputResponses`, `Parameters` and `OmitRequestContent`, and `ToolCall` takes `InputResponses`. `InputRequired.Methods` still works. `CaptureToolCall` given a round as its `Response` logs one warning and sends nothing, or the failed call without the round. `requestState` is no longer recorded in any `$mcp_response`, so a result such as `{"requestState": "..."}` is recorded as `{}`.

posthogmcpsdk: send the new properties, apply `WithProperties` and `WithEventOptions` to `$mcp_input_required`, and record rounds on go-sdk v1.9.0, where they were failed tool calls. A call from a client on an earlier revision that go-sdk cannot get the answer from now has `$mcp_error_type: "input_required"`.

posthogmcpgo: on mcp-go v1, send `$mcp_input_required` for rounds, which were counted as tool calls, with the same properties, and apply `WithProperties` and `WithEventOptions` to it. A call from a client on an earlier revision that mcp-go cannot get the answer from has `$mcp_error_type: "input_required"`. Both adapters require core `v2.15.0`, the release this changeset produces.
