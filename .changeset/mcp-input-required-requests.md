---
"posthog-go": minor
---

posthogmcp: record what an `input_required` round asks and what the user chose. `$mcp_input_required` now carries `$mcp_input_requests`, the round's requests with personal data removed from each message and pre-filled form values dropped, and `$mcp_parameters`. The event a retry produces carries `$mcp_input_responses`, which keeps only each answer's `action`. `InputRequired` takes `InputRequests`, `InputResponses`, `Parameters` and `OmitRequestContent`, and `ToolCall` takes `InputResponses`. `InputRequired.Methods` still works.

posthogmcpsdk: send the new properties, apply `WithProperties` and `WithEventOptions` to `$mcp_input_required`, and record rounds on go-sdk v1.9.0, where they were failed tool calls. A call from a client on an earlier revision that go-sdk cannot get the answer from now has `$mcp_error_type: "input_required"`. `requestState` no longer reaches `$mcp_response`.

posthogmcpgo: on mcp-go v1, send `$mcp_input_required` for rounds, which were counted as tool calls, with the same properties. Both adapters require core `v2.13.0`, the release this changeset produces.
