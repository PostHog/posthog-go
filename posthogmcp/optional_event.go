package posthogmcp

import (
	"context"
	"errors"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
)

// EventContext is what $mcp_unknown_tool, $mcp_input_required, and
// $mcp_missing_capability carry besides their own fields. Each field is
// captured, redacted, and bounded like the ToolCall field of the same name.
type EventContext struct {
	// DistinctID falls back to the RequestContext's, then SessionID, then "anonymous".
	DistinctID string
	// SessionID is captured as $session_id. A valid ConversationID replaces it.
	SessionID string
	// SessionSource is captured as $mcp_session_source, as ToolCall.SessionSource.
	SessionSource SessionSource
	// Groups is captured as $groups.
	Groups posthog.Groups
	// SetProperties is captured as $set, and needs an explicit DistinctID.
	SetProperties posthog.Properties

	ServerName      string
	ServerVersion   string
	ClientName      string
	ClientVersion   string
	ProtocolVersion string
	ConversationID  string
	ClientUserAgent string
	VendorClient    string
	// RequestMeta is the request's _meta as the client sent it, decoded from
	// JSON. The capabilities it declares are captured as
	// $mcp_client_capabilities on this event, by the rules ToolCall.RequestMeta
	// describes.
	RequestMeta map[string]any

	// Properties adds custom event metadata. $mcp_* and identity control keys
	// are reserved; use the fields above instead, and EventOptions for person
	// processing.
	Properties posthog.Properties
	// EventOptions sets capture options, such as process_person_profile, on
	// the event, over the RequestContext's. Without a DistinctID,
	// process_person_profile is set to false, though BeforeSend can change it.
	EventOptions posthog.Options
	// Timestamp is the time of the event. When zero, the PostHog client stamps
	// the time it enqueues the event.
	Timestamp time.Time
}

func (c EventContext) toolCall(toolName string) ToolCall {
	return ToolCall{
		ToolName:        toolName,
		DistinctID:      c.DistinctID,
		SessionID:       c.SessionID,
		SessionSource:   c.SessionSource,
		Groups:          c.Groups,
		SetProperties:   c.SetProperties,
		ServerName:      c.ServerName,
		ServerVersion:   c.ServerVersion,
		ClientName:      c.ClientName,
		ClientVersion:   c.ClientVersion,
		ProtocolVersion: c.ProtocolVersion,
		ConversationID:  c.ConversationID,
		ClientUserAgent: c.ClientUserAgent,
		VendorClient:    c.VendorClient,
		RequestMeta:     c.RequestMeta,
		Properties:      c.Properties,
		EventOptions:    c.EventOptions,
		Timestamp:       c.Timestamp,
	}
}

// UnknownTool describes a call that named a tool the server has not
// registered.
type UnknownTool struct {
	EventContext
	// ToolName is the name the agent sent, captured as $mcp_tool_name and
	// redacted as free text. It is required and not blank.
	ToolName string
}

// InputRequired describes one input_required round a client received. The
// call is not complete: the retry that completes it is a ToolCall.
type InputRequired struct {
	EventContext
	// ToolName is required and not blank.
	ToolName string
	// Duration is how long this round took, and must not be negative.
	Duration time.Duration
	// InputRequests is the round's inputRequests as the tool returned them: an
	// MCP SDK's map, a decoded JSON object, or raw JSON. Their methods are captured
	// as $mcp_input_request_methods. $mcp_input_requests keeps an elicitation
	// without _meta, task, or the default values of a form, with credentials
	// redacted and personal data redacted from its message, and only the method of
	// any other request. Never pass the result's requestState.
	InputRequests any
	// OmitRequestContent keeps only each request's method and, for an
	// elicitation, its mode, for a server that does not capture responses.
	OmitRequestContent bool
	// InputResponses is the request's inputResponses when it was itself a retry,
	// as ToolCall.InputResponses.
	InputResponses any
	// Parameters is captured as $mcp_parameters, as ToolCall.Parameters.
	Parameters any
	// Methods is the method of each input request, in the order of the
	// requests' keys and duplicates kept, captured as
	// $mcp_input_request_methods. It is for a caller without the requests, and
	// is ignored when InputRequests holds any.
	Methods []string
}

// MissingCapability describes one report an agent made through the virtual
// tool that asks for a capability the server lacks.
type MissingCapability struct {
	EventContext
	// ToolName is the virtual tool's name, captured as $mcp_resource_name. It is
	// required and not blank.
	ToolName string
	// Intent is the agent's report, captured as $mcp_intent with source
	// context_parameter, redacted and bounded like ToolCall.Intent.
	Intent string
	// LLMModel is captured as $mcp_llm_model, like ToolCall.LLMModel.
	LLMModel string
	// LLMModelSource is like ToolCall.LLMModelSource.
	LLMModelSource ModelSource
}

// CaptureUnknownTool validates, transforms, and enqueues one
// $mcp_unknown_tool event. It is not a tool call, and enqueues no
// $mcp_tool_call or $exception.
func (a *Analytics) CaptureUnknownTool(ctx context.Context, event UnknownTool) error {
	return a.captureOptional(ctx, event.toolCall(event.ToolName), func(p preparedToolCall) (posthog.Capture, error) {
		p.toolName = boundedFreeText(event.ToolName, maxResourceNameBytes)
		return p.buildOptionalEvent(eventUnknownTool, posthog.NewProperties().Set(propertyToolName, p.toolName))
	})
}

// CaptureInputRequired validates, transforms, and enqueues one
// $mcp_input_required event: what the round asks for and, on a retry that asks
// again, what the user chose for the round before it.
func (a *Analytics) CaptureInputRequired(ctx context.Context, event InputRequired) error {
	call := event.toolCall(event.ToolName)
	call.Duration = event.Duration
	call.Parameters = event.Parameters
	call.InputResponses = event.InputResponses
	requests := readInputRequests(event.InputRequests, event.OmitRequestContent)
	methods := inputRequestMethods(requests)
	if len(requests) == 0 {
		methods = boundInputRequestMethods(event.Methods)
	}
	return a.captureOptional(ctx, call, func(p preparedToolCall) (posthog.Capture, error) {
		specific := posthog.NewProperties().
			Set(propertyToolName, p.toolName).
			Set(propertyDurationMS, float64(event.Duration)/float64(time.Millisecond)).
			Set(propertyInputRequestMethods, methods).
			Set(propertyInputRequests, capturedInputRequests(requests))
		p.setInputResponses(specific)
		if p.parameters != nil {
			specific[propertyParameters] = p.parameters
		}
		return p.buildStagedEvent(eventInputRequired, specific, inputRequiredStages)
	})
}

// CaptureMissingCapability validates, transforms, and enqueues one
// $mcp_missing_capability event, with the virtual tool's name as
// $mcp_resource_name. It is not a tool call, and enqueues no $mcp_tool_call
// or $exception.
func (a *Analytics) CaptureMissingCapability(ctx context.Context, event MissingCapability) error {
	call := event.toolCall(event.ToolName)
	call.Intent = event.Intent
	call.LLMModel = event.LLMModel
	call.LLMModelSource = event.LLMModelSource
	return a.captureOptional(ctx, call, func(p preparedToolCall) (posthog.Capture, error) {
		specific := posthog.NewProperties().Set(propertyResourceName, p.toolName)
		p.setModelAndIntentProperties(specific)
		return p.buildOptionalEvent(eventMissingCapability, specific)
	})
}

func (a *Analytics) captureOptional(ctx context.Context, call ToolCall, build func(preparedToolCall) (posthog.Capture, error)) error {
	call, enqueueCtx, err := a.withContext(ctx, call)
	if err != nil {
		return err
	}
	prepared, err := prepareToolCall(call, a.cfg.captureErrorMessages)
	if err != nil {
		return err
	}
	capture, err := build(prepared)
	if err != nil {
		return err
	}
	return a.enqueue(enqueueCtx, []namedMessage{{name: capture.Event, message: capture}})
}

// buildOptionalEvent builds an event of specific and the identity every MCP
// event carries. Custom properties, then $set, are dropped when the
// event is too large.
func (p preparedToolCall) buildOptionalEvent(event string, specific posthog.Properties) (posthog.Capture, error) {
	return p.buildStagedEvent(event, specific, optionalStages)
}

// buildStagedEvent is buildOptionalEvent with the stages that fit the event.
func (p preparedToolCall) buildStagedEvent(event string, specific posthog.Properties, stages []optionalStage) (posthog.Capture, error) {
	p.setIdentityProperties(specific)
	for _, stage := range stages {
		if stage.shrink != nil {
			stage.shrink(specific)
		}
		properties := mergeProperties(specific, p.customOrLibrary(!stage.dropCustom))
		applyIdentityProperties(properties, p, !stage.dropSet)
		if stage.dropCapabilities {
			delete(properties, propertyClientCapabilities)
		}
		capture := posthog.Capture{
			DistinctId: p.distinctID,
			Event:      event,
			Timestamp:  p.call.Timestamp,
			Properties: properties,
			Options:    p.options(),
			Groups:     p.groups,
		}
		size, err := messageSize(capture)
		if err != nil {
			return posthog.Capture{}, err
		}
		if size <= maxEventBytes {
			return capture, nil
		}
	}
	return posthog.Capture{}, errors.New("posthogmcp: required " + event + " event exceeds 102400 bytes")
}
