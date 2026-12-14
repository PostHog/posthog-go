// Package posthogmcp builds and enqueues canonical PostHog analytics events for Model
// Context Protocol activity without depending on a particular MCP framework.
//
// Applications own the PostHog client lifecycle and pass completed tool calls
// to Analytics. Tool parameters, responses, intent, and error messages are
// sanitized and bounded before they are queued. A call that names an
// unregistered tool, an input_required round the client receives, and a report
// of a missing capability, are not tool calls: [Analytics.CaptureUnknownTool],
// [Analytics.CaptureInputRequired], and [Analytics.CaptureMissingCapability]
// send their own events. Pass a round's inputRequests and a retry's
// inputResponses as received: the package keeps what the server asked and what
// the user chose, and never what the user answered. Parameter or response JSON
// exceeding 1 MiB after media redaction is replaced with an omission marker.
// Pass each request's _meta as RequestMeta: the capabilities a 2026-07-28
// request declares there are recorded as $mcp_client_capabilities.
//
// MCP events carry $lib posthog-go-mcp and $lib_version set to the SDK
// version. ToolCall.Properties, the EventContext's Properties and the request
// context's properties can set either one, key by key like other properties,
// so set both together. A $lib that is not a non-empty string gets the MCP
// pair. BeforeSend can change either.
package posthogmcp
