package posthogmcpgo

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
)

// Identity describes the PostHog identity associated with an MCP tool call.
type Identity struct {
	DistinctID    string
	Groups        posthog.Groups
	SetProperties posthog.Properties
}

// IdentityResolver resolves the PostHog identity for a tool call. It receives
// the request as the client sent it, including the analytics arguments.
type IdentityResolver func(context.Context, mcp.CallToolRequest) (Identity, error)

// PropertiesResolver resolves additional PostHog properties for a completed
// tool call, or for an input_required round, whose result asks for input.
type PropertiesResolver func(
	context.Context,
	mcp.CallToolRequest,
	*mcp.CallToolResult,
	error,
) (posthog.Properties, error)

// EventOptionsResolver resolves PostHog capture options, such as
// process_person_profile, for a completed tool call or an input_required round.
type EventOptionsResolver func(
	context.Context,
	mcp.CallToolRequest,
	*mcp.CallToolResult,
	error,
) (posthog.Options, error)

// ErrorHandler receives instrumentation failures. Its errors and panics never
// alter the MCP response.
type ErrorHandler func(context.Context, error)

// Option configures MCP server instrumentation.
type Option func(*config)

type config struct {
	analytics         *posthogmcp.Analytics
	identity          IdentityResolver
	properties        PropertiesResolver
	eventOptions      EventOptionsResolver
	errorHandler      ErrorHandler
	captureParameters bool
	captureResponses  bool
	contextParameter  bool
	captureModel      bool
	conversationID    bool
	serverName        string
	serverVersion     string
	now               func() time.Time
}

func defaultConfig(analytics *posthogmcp.Analytics) *config {
	return &config{
		analytics:         analytics,
		captureParameters: true,
		captureResponses:  true,
		contextParameter:  true,
		captureModel:      true,
		conversationID:    true,
		now:               time.Now,
	}
}

// WithIdentity configures application-specific identity resolution. The
// resolver runs once per tools/call as it arrives, before the handler, whose
// context then carries the distinct ID for custom events.
func WithIdentity(resolver IdentityResolver) Option {
	return func(cfg *config) { cfg.identity = resolver }
}

// WithCaptureParameters controls capture of raw tool arguments, on tool calls and
// on input_required rounds. It is enabled by default.
func WithCaptureParameters(enabled bool) Option {
	return func(cfg *config) { cfg.captureParameters = enabled }
}

// WithCaptureResponses controls capture of tool results as $mcp_response, and of
// what an input_required round asks as $mcp_input_requests, which otherwise
// keeps only what kind of input it asks for. It is enabled by default.
//
// A call's event still carries the size of its result as $mcp_response_bytes,
// rounded up to the next multiple of 1,024 bytes. Remove that property in the
// client's BeforeSend to keep the size out too; it is still measured.
//
// Disabling it does not cover failures: the text of an
// IsError result is still sent as $mcp_error_message and in a $exception
// event, unless the recorder is created with
// posthogmcp.WithCaptureErrorMessages(false).
func WithCaptureResponses(enabled bool) Option {
	return func(cfg *config) { cfg.captureResponses = enabled }
}

// WithContextParameter controls whether tools are advertised with a required
// context argument in which the agent states why it is calling the tool,
// captured as the event's intent. The argument is removed before the tool's
// handler sees the call. Tools that declare their own context argument keep
// it, and its value is captured as tool data in $mcp_parameters, not as the
// intent. It is enabled by default.
func WithContextParameter(enabled bool) Option {
	return func(cfg *config) { cfg.contextParameter = enabled }
}

// WithConversationID controls conversation anchoring, which keeps the calls
// of one agent conversation in one $session_id where the transport carries no
// session, as on stateless HTTP. Tools are advertised with an optional
// conversation_id argument. A call that arrives with neither a transport
// session nor a valid handle gets a new UUIDv7 handle: added as a
// "conversation_id" key to a result that is one text block holding a JSON
// object, else appended to its result as a {"conversation_id": ...} text block.
// The agent echoes it on later calls. A valid handle sets $mcp_conversation_id and the $session_id derived
// from it. A client conversation id, such as ChatGPT's openai/session, outranks
// the handle, and ChatGPT, which sends one on every call, is advertised no
// conversation_id and minted no handle, which needs the hooks Instrument adds:
// pass it after server.WithHooks. The argument is removed before the
// tool's handler sees the call, and tools that declare their own
// conversation_id keep it. It is enabled by default.
func WithConversationID(enabled bool) Option {
	return func(cfg *config) { cfg.conversationID = enabled }
}

// WithCaptureModel controls capture of the model that made each call. The
// model comes from the client's own request metadata when it names one, else
// from an llm_model argument the agent fills in, advertised as required and
// removed before the tool's handler sees the call, like context. Tools that
// declare their own llm_model argument keep it, and its value is not read as
// the model. It is enabled by default.
func WithCaptureModel(enabled bool) Option {
	return func(cfg *config) { cfg.captureModel = enabled }
}

// WithProperties configures application-specific event properties.
func WithProperties(resolver PropertiesResolver) Option {
	return func(cfg *config) { cfg.properties = resolver }
}

// WithEventOptions configures application-specific capture options for
// $mcp_tool_call, its $exception, and $mcp_input_required, as
// posthogmcp.ToolCall.EventOptions. A
// call without a distinct ID still gets process_person_profile set to false.
// An error or panic is reported to the ErrorHandler and the call is captured
// without these options.
func WithEventOptions(resolver EventOptionsResolver) Option {
	return func(cfg *config) { cfg.eventOptions = resolver }
}

// WithServerInfo adds the MCP server name and version to captured tool calls.
func WithServerInfo(name, version string) Option {
	return func(cfg *config) {
		cfg.serverName = name
		cfg.serverVersion = version
	}
}

// WithErrorHandler configures instrumentation error reporting. The default is
// a no-op.
func WithErrorHandler(handler ErrorHandler) Option {
	return func(cfg *config) { cfg.errorHandler = handler }
}

func (cfg *config) injectedArguments() []analyticsArgument {
	var arguments []analyticsArgument
	if cfg.contextParameter {
		arguments = append(arguments, contextParameter)
	}
	if cfg.captureModel {
		arguments = append(arguments, modelParameter)
	}
	if cfg.conversationID {
		arguments = append(arguments, conversationParameter)
	}
	return arguments
}
