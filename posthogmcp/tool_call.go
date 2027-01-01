package posthogmcp

import (
	"time"

	posthog "github.com/posthog/posthog-go/v2"
)

// IntentSource identifies how an MCP tool-call intent was obtained.
type IntentSource string

const (
	// IntentSourceContextParameter means the MCP client supplied the intent in a
	// tool context parameter.
	IntentSourceContextParameter IntentSource = "context_parameter"
	// IntentSourceInferred means the host application inferred the intent.
	IntentSourceInferred IntentSource = "inferred"
)

// ModelSource identifies how an MCP tool-call LLM model name was obtained.
type ModelSource string

const (
	// ModelSourceClientMetadata means the MCP client's own metadata named the
	// model.
	ModelSourceClientMetadata ModelSource = "client_metadata"
	// ModelSourceSelfReported means the calling agent reported the model.
	ModelSourceSelfReported ModelSource = "self_reported"
)

// ToolCall describes one completed MCP tool invocation.
type ToolCall struct {
	// ToolName is required and not blank. It is captured as $mcp_tool_name and
	// $mcp_resource_name.
	ToolName string
	// ToolDescription is captured as $mcp_tool_description.
	ToolDescription string
	// ToolCategory is captured as $mcp_tool_category.
	ToolCategory string

	// DistinctID is the event's distinct ID. When empty, the ID falls back to
	// the RequestContext's, then SessionID, then "anonymous", and no person
	// profile is processed.
	DistinctID string
	// SessionID is captured as $session_id and is the distinct ID fallback. A
	// valid ConversationID replaces it with the session derived from the handle.
	SessionID string
	// SessionSource is captured as $mcp_session_source. A valid
	// ConversationID replaces SessionID and sets it to SessionSourceConversation,
	// unless it is SessionSourceHost, which keeps SessionID and the handle, or
	// SessionSourceClientMetadata, which keeps SessionID and drops the handle.
	// A call with no session at all gets a generated one.
	SessionSource SessionSource
	// Groups is captured as $groups on both events.
	Groups posthog.Groups
	// SetProperties is captured as $set on $mcp_tool_call. It needs an explicit
	// DistinctID and is dropped without one.
	SetProperties posthog.Properties

	// ServerName is captured as $mcp_server_name on both events.
	ServerName string
	// ServerVersion is captured as $mcp_server_version on both events.
	ServerVersion string
	// ClientName is captured as $mcp_client_name on both events.
	ClientName string
	// ClientVersion is captured as $mcp_client_version on both events.
	ClientVersion string
	// ProtocolVersion is captured as $mcp_protocol_version on both events.
	ProtocolVersion string
	// RequestMeta is the request's _meta as the client sent it, decoded from
	// JSON, reserved io.modelcontextprotocol/ keys included. The capabilities
	// the request declares under io.modelcontextprotocol/clientCapabilities
	// are captured as $mcp_client_capabilities on $mcp_tool_call, never on the
	// $exception: a sorted array of the declared capability names, and []
	// when it declares none. Without that key, or when its value is not a
	// JSON object, the property is not sent. Nothing else of _meta is captured:
	// the model is not read from it, so set LLMModel.
	// Pass it as decoded from JSON, each object a map[string]any, such as
	// go-sdk's req.Params.Meta or mcp-go's req.Params.Meta.AdditionalFields.
	RequestMeta map[string]any

	// ConversationID is captured as $mcp_conversation_id on both events, since it
	// joins tool calls into a conversation. Only a UUIDv7-shaped value is kept,
	// lowercased, and anything else is dropped.
	ConversationID string
	// ClientUserAgent is the HTTP User-Agent header of the request, captured as
	// $mcp_client_user_agent on $mcp_tool_call with credentials redacted.
	ClientUserAgent string
	// VendorClient is the client vendor the transport reported, captured as
	// $mcp_vendor_client on $mcp_tool_call.
	VendorClient string
	// LLMModel is the model that made the call, captured as $mcp_llm_model on
	// $mcp_tool_call. A blank value or "unknown" is not recorded.
	LLMModel string
	// LLMModelSource says where LLMModel came from and defaults to
	// ModelSourceSelfReported. It is only recorded, and only validated, with a model.
	LLMModelSource ModelSource

	// Intent is the agent's stated reason for the call. When it arrives as a
	// tool argument, remove that argument from Parameters: Parameters only has
	// credentials redacted, while Intent also has personal data redacted.
	Intent string
	// IntentSource says how Intent was obtained and defaults to
	// IntentSourceContextParameter. It is only recorded with an Intent.
	IntentSource IntentSource

	// Parameters is captured as $mcp_parameters as given, like the manual
	// capture APIs in the Python and TypeScript SDKs. Automatic
	// instrumentation passes the JSON-RPC request here, as
	// {"request": {"method": "tools/call", "params": {"name": ..., "arguments": ...}}}.
	Parameters any
	// Response is captured as $mcp_response with credentials and media content
	// redacted. A response too large to process is replaced by a marker. A
	// response that is an input_required round belongs to CaptureInputRequired.
	//
	// When it is an MCP tool result, its size is captured as $mcp_response_bytes
	// on $mcp_tool_call: the UTF-8 bytes of its content and structuredContent as
	// JSON, before redaction. Pass the tool's own result, without anything added
	// for delivery, such as a conversation handle.
	Response any
	// OmitResponse keeps Response out of the event, for a server that does not
	// capture responses. Its size is still captured, rounded up to the next
	// multiple of 1,024 bytes. Remove $mcp_response_bytes in BeforeSend to keep
	// it out too, or leave Response empty so that it is not measured.
	OmitResponse bool

	// InputResponses is the request's inputResponses as the client sent them,
	// when the call is a retry that answers an input_required round: an MCP
	// SDK's map, a decoded JSON object, or raw JSON. Only each answer's action
	// ("accept", "decline", or "cancel") is captured, as $mcp_input_responses.
	// What the user answered never is.
	InputResponses any

	// Duration is captured as $mcp_duration_ms and must not be negative.
	Duration time.Duration
	// IsError marks a failed call that has no Go error, such as an MCP result
	// with isError set. A non-nil Error implies IsError.
	IsError bool
	// Error is the failure, if any. When set, it is also captured as a
	// $exception unless exception autocapture is disabled.
	Error error
	// ErrorType is a coarse category captured as $mcp_error_type. Prefer one of
	// the ErrorType constants, such as ErrorTypeValidation or ErrorTypeTimeout,
	// which PostHog's MCP Analytics groups failures by. When empty it is the Go
	// type of Error, such as fs.PathError, else "Error". The $exception event
	// always carries the Go type of Error.
	ErrorType string

	// Properties adds custom event metadata. $mcp_* and identity control keys
	// are reserved; use the corresponding ToolCall fields instead, and
	// EventOptions for person processing.
	Properties posthog.Properties
	// EventOptions sets capture options, such as process_person_profile, on
	// both events, over the RequestContext's. Without a DistinctID,
	// process_person_profile is set to false, though BeforeSend can change it.
	EventOptions posthog.Options
	// Timestamp is the time of the event. When zero, the PostHog client stamps
	// the time it enqueues the event.
	Timestamp time.Time
}

// SessionSource says what produced an event's $session_id, captured as
// $mcp_session_source.
type SessionSource string

const (
	// SessionSourceHost means the server's own session resolver chose the session.
	SessionSourceHost SessionSource = "host"
	// SessionSourceClientMetadata means a client conversation id in the
	// request's _meta chose it. See ReadClientConversation.
	SessionSourceClientMetadata SessionSource = "client_metadata"
	// SessionSourceConversation means a conversation handle chose it.
	SessionSourceConversation SessionSource = "conversation"
	// SessionSourceTransport means a transport session id chose it.
	SessionSourceTransport SessionSource = "transport"
	// SessionSourceGenerated means the SDK generated it, for a one-client
	// connection or a single request.
	SessionSourceGenerated SessionSource = "generated"
)
