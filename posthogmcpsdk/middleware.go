package posthogmcpsdk

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
)

const (
	methodCallTool              = "tools/call"
	methodListTools             = "tools/list"
	notificationToolListChanged = "notifications/tools/list_changed"
)

// Instrument adds PostHog tool-call analytics to server receiving middleware,
// and the sending middleware described in [Middleware]. Install other
// receiving middleware before or after Instrument according to whether its
// work should be included in the measured duration. A nil analytics installs
// middleware that changes nothing, as [NewMiddleware] describes.
func Instrument(server *mcpsdk.Server, analytics *posthogmcp.Analytics, opts ...Option) {
	m := NewMiddleware(analytics, opts...)
	server.AddReceivingMiddleware(m.Receiving)
	server.AddSendingMiddleware(m.Sending)
}

// Middleware is what [Instrument] installs, for servers that order their
// middleware by hand. Install Receiving with Server.AddReceivingMiddleware and
// Sending with Server.AddSendingMiddleware.
//
// Receiving records terminal tools/call requests without changing their
// error or panic behavior, or their result beyond the conversation handle
// described at [WithConversationID]. It also adds the enabled analytics
// arguments (context, llm_model, and conversation_id) to tools/list results
// and removes them from tools/call arguments, according to what it learned
// about each tool from tools/list.
//
// Sending forgets what Receiving learned whenever the server sends
// notifications/tools/list_changed, so a tool registered again with a new
// schema is handled by that schema. Without it, the old one still decides
// which arguments are removed. go-sdk sends the notification a few
// milliseconds after a change, and only to connected sessions when the tools
// capability allows it. A tool added or replaced while no session is
// connected is recognized within ten seconds, when Receiving lists tools
// again.
type Middleware struct {
	Receiving mcpsdk.Middleware
	Sending   mcpsdk.Middleware
}

// NewMiddleware returns the [Middleware] [Instrument] installs. A nil analytics
// reports one error, through the WithErrorHandler handler when one is set and
// the standard logger otherwise, and returns middleware that passes every
// request and notification through unchanged, so analytics setup never stops
// the server.
func NewMiddleware(analytics *posthogmcp.Analytics, opts ...Option) Middleware {
	if analytics == nil {
		return disabledMiddleware(opts)
	}
	cfg := defaultConfig(analytics)
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	tools := newToolCatalog(cfg.injectedArguments(), cfg.now)
	m := &middleware{config: cfg, tools: tools, sessions: newSessionResolver(cfg.now)}
	if cfg.missingCapabilityTool != "" {
		virtual := missingCapabilityTool(cfg.missingCapabilityTool)
		m.virtual, m.virtualInfo = tools.present(virtual, false)
		m.handleFreeVirtual, _ = tools.present(virtual, true)
	}
	return Middleware{Receiving: m.receive, Sending: m.send}
}

type middleware struct {
	*config
	tools       *toolCatalog
	sessions    *sessionResolver
	virtual     *mcpsdk.Tool
	virtualInfo toolInfo
	// handleFreeVirtual is virtual as a handle-free client is shown it.
	handleFreeVirtual *mcpsdk.Tool
}

func (m *middleware) receive(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		switch method {
		case methodListTools:
			gen := m.tools.generation()
			result, err := next(ctx, method, req)
			if page, ok := result.(*mcpsdk.ListToolsResult); ok && err == nil {
				return m.advertise(ctx, gen, page, clientConversation(req, listingMeta(req)).HandleFree), nil
			}
			return result, err
		case methodCallTool:
			toolRequest, ok := req.(*mcpsdk.CallToolRequest)
			if !ok || toolRequest == nil || toolRequest.Params == nil {
				m.report(ctx, errors.New("posthogmcpsdk: tools/call received an unexpected request type"))
				return next(ctx, method, req)
			}
			session, release := m.transportSession(toolRequest)
			defer release()
			call := m.prepare(ctx, next, toolRequest, session)
			started := time.Now()
			result, handlerErr := next(call.scoped(ctx), method, call.dispatch)
			if call.missingCapability {
				// go-sdk answers a name it does not know with its unknown tool
				// error, after the middleware inside Instrument has run.
				if isUnknownTool(handlerErr, toolRequest.Params.Name) {
					result, handlerErr = missingCapabilityResult(), nil
				} else {
					call.missingCapability = false
				}
			}
			delivered := m.deliverConversation(ctx, &call, result, handlerErr)
			m.observeSafely(ctx, call, result, handlerErr, started)
			return delivered, handlerErr
		default:
			return next(ctx, method, req)
		}
	}
}

func (m *middleware) send(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		if method == notificationToolListChanged {
			// go-sdk sends one change to each connected session in turn, so
			// this runs once per session. Invalidating only swaps in an empty
			// generation, and the sends go out back to back, so the repeats
			// cost at most a tools/list learned in between being learned again.
			m.tools.invalidate()
		}
		return next(ctx, method, req)
	}
}

// preparedCall is a tools/call as instrumentation sees it before dispatch.
type preparedCall struct {
	request           *mcpsdk.CallToolRequest
	dispatch          *mcpsdk.CallToolRequest
	arguments         toolArguments
	tool              toolInfo
	client            posthogmcp.ClientConversation
	conversation      conversation
	session           callSession
	identity          Identity
	missingCapability bool
}

type callSession struct {
	id     string
	source posthogmcp.SessionSource
}

func (call preparedCall) eventSession() callSession {
	switch {
	case call.client.SessionID != "":
		return callSession{id: call.client.SessionID, source: posthogmcp.SessionSourceClientMetadata}
	case call.conversation.id != "":
		return callSession{id: deterministicSessionID(call.conversation.id), source: posthogmcp.SessionSourceConversation}
	default:
		return call.session
	}
}

// A handle minted for this call counts as delivered: that is known only once
// the handler returns, and the host's client sends the custom event at once.
func (call preparedCall) scoped(ctx context.Context) context.Context {
	session := call.eventSession()
	host, _ := posthog.RequestContextFromContext(ctx)
	person := cmp.Or(call.identity.DistinctID, host.DistinctId) != ""
	ctx = posthogmcp.WithCallContext(ctx, session.id, session.source, call.identity.DistinctID)
	return posthog.WithRequestContext(ctx, posthog.RequestContext{Properties: call.identity.eventProperties(person)})
}

// eventProperties are the $groups and $set the call's own events carry. As
// there, $set needs a person: the resolved or the host's distinct ID.
func (identity Identity) eventProperties(person bool) posthog.Properties {
	properties := posthog.Properties{}
	if len(identity.Groups) > 0 {
		properties["$groups"] = identity.Groups
	}
	if person && len(identity.SetProperties) > 0 {
		properties["$set"] = identity.SetProperties
	}
	return properties
}

// conversation is the conversation handle of a tools/call, and whether the
// middleware minted it for this call, so the agent has yet to receive it.
type conversation struct {
	id     string
	minted bool
}

var conversationIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-7[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

// resolveConversation keeps an echoed handle only if it is UUIDv7-shaped,
// since its derived $session_id would otherwise merge every caller that
// invents the same string. Without one, a request that carries no transport
// session gets a new handle.
func resolveConversation(req *mcpsdk.CallToolRequest, arguments toolArguments, client posthogmcp.ClientConversation) conversation {
	if client.SessionID != "" {
		return conversation{}
	}
	if echoed := echoedConversation(arguments); echoed.id != "" {
		return echoed
	}
	if carriesSession(req) || client.HandleFree {
		return conversation{}
	}
	return conversation{id: uuid.Must(uuid.NewV7()).String(), minted: true}
}

func clientConversation(req mcpsdk.Request, meta mcpsdk.Meta) posthogmcp.ClientConversation {
	var userAgent string
	if extra := req.GetExtra(); extra != nil {
		userAgent = extra.Header.Get("User-Agent")
	}
	return posthogmcp.ReadClientConversation(userAgent, requestClient(req, meta).Name, meta)
}

func listingMeta(req mcpsdk.Request) mcpsdk.Meta {
	if listing, ok := req.(*mcpsdk.ListToolsRequest); ok && listing.Params != nil {
		return listing.Params.Meta
	}
	return nil
}

// requestClient is the client req identifies: from its _meta, a replayed
// session token, or the initialize of its go-sdk session, which go-sdk binds to
// one client (on stateless HTTP it is the request's own). go-sdk's synthesized
// initialize, which names neither client info nor capabilities, is no handshake.
func requestClient(req mcpsdk.Request, meta mcpsdk.Meta) posthogmcp.Client {
	var protocolHeader string
	var token posthogmcp.SessionToken
	if extra := req.GetExtra(); extra != nil {
		protocolHeader = extra.Header.Get("Mcp-Protocol-Version")
		token, _ = posthogmcp.ReadSessionToken(extra.Header.Get("Mcp-Session-Id"))
	}
	var initialize posthogmcp.Client
	if session, _ := req.GetSession().(*mcpsdk.ServerSession); session != nil {
		if params := session.InitializeParams(); params != nil && (params.ClientInfo != nil || params.Capabilities != nil) {
			initialize.ProtocolVersion = params.ProtocolVersion
			if params.ClientInfo != nil {
				initialize.Name, initialize.Version = params.ClientInfo.Name, params.ClientInfo.Version
			}
		}
	}
	return posthogmcp.ResolveClient(meta, protocolHeader, token, initialize)
}

// echoedConversation is the handle the agent sent, if it is UUIDv7-shaped.
func echoedConversation(arguments toolArguments) conversation {
	if id := arguments.text(conversationArgument); conversationIDPattern.MatchString(id) {
		return conversation{id: strings.ToLower(id)}
	}
	return conversation{}
}

func (m *middleware) advertise(ctx context.Context, gen *catalogGeneration, page *mcpsdk.ListToolsResult, handleFree bool) (advertised *mcpsdk.ListToolsResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: tools/list panic (%T)", recovered))
			advertised = page
		}
	}()
	copied := *page
	copied.Tools = m.tools.advertise(gen, page.Tools, handleFree)
	if m.virtual != nil && page.NextCursor == "" && !m.serverRegistersVirtualName(gen, page.Tools) {
		virtual := m.virtual
		if handleFree {
			virtual = m.handleFreeVirtual
		}
		copied.Tools = append(copied.Tools, virtual)
	}
	return &copied
}

// The last page is checked itself because the catalog does not learn it when the
// generation was invalidated during the listing.
func (m *middleware) serverRegistersVirtualName(gen *catalogGeneration, lastPage []*mcpsdk.Tool) bool {
	return m.tools.registers(gen, m.missingCapabilityTool) ||
		slices.ContainsFunc(lastPage, func(tool *mcpsdk.Tool) bool { return tool.Name == m.missingCapabilityTool })
}

func (m *middleware) prepare(ctx context.Context, next mcpsdk.MethodHandler, req *mcpsdk.CallToolRequest, session callSession) (call preparedCall) {
	call = preparedCall{request: req, dispatch: req, arguments: parseArguments(req.Params.Arguments), session: session}
	defer func() {
		if recovered := recover(); recovered != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: tools/call preparation panic (%T)", recovered))
			call.dispatch = req
		}
	}()

	tool, err := m.tools.lookup(ctx, next, req)
	if err != nil {
		m.report(ctx, err)
	}
	call.tool = tool
	if m.virtual != nil && !tool.registered && req.Params.Name == m.missingCapabilityTool {
		call.tool, call.missingCapability = m.virtualInfo, true
	}
	call.client = clientConversation(req, req.Params.Meta)
	call.identity = m.resolveIdentity(ctx, req)
	if call.tool.injects(conversationArgument) {
		call.conversation = resolveConversation(req, call.arguments, call.client)
	}
	if call.arguments.hasAny(call.tool.injected) {
		arguments, err := json.Marshal(call.arguments.without(call.tool.injected...))
		if err != nil {
			return call
		}
		params := *req.Params
		params.Arguments = arguments
		dispatch := *req
		dispatch.Params = &params
		call.dispatch = &dispatch
	}
	return call
}

// deliverConversation returns result carrying the call's conversation handle:
// mirrored into structuredContent when the tool's output schema declares
// _mcp_instructions, and, when the handle is new, in the result's content as
// withHandle delivers it. A
// new handle the result cannot carry, or that never reaches the agent because
// go-sdk sends only handlerErr, is forgotten, so no event names a
// conversation the agent never received.
func (m *middleware) deliverConversation(ctx context.Context, call *preparedCall, result mcpsdk.Result, handlerErr error) (delivered mcpsdk.Result) {
	handle := call.conversation
	if handle.minted {
		call.conversation = conversation{}
	}
	mirror := call.tool.instructions && !call.client.HandleFree
	if handle.id == "" || handlerErr != nil || !(handle.minted || mirror) {
		return result
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: conversation delivery panic (%T)", recovered))
			delivered = result
		}
	}()
	toolResult, _ := result.(*mcpsdk.CallToolResult)
	if toolResult == nil || awaitsInput(call.request, toolResult) {
		return result
	}
	copied := *toolResult
	if mirror {
		copied.StructuredContent = withConversationInstructions(copied.StructuredContent, handle.id)
	}
	if handle.minted {
		copied.Content = withHandle(copied.Content, handle.id)
	}
	call.conversation = handle
	return &copied
}

// withHandle gives the agent a minted handle: folded into the text of content
// that is exactly one text block holding a JSON object, else in a text block
// appended to content. It copies what it changes: the capture reads the
// tool's own result.
func withHandle(content []mcpsdk.Content, id string) []mcpsdk.Content {
	if len(content) == 1 {
		if text, ok := content[0].(*mcpsdk.TextContent); ok && text != nil {
			if folded, ok := foldHandle(text.Text, id); ok {
				copied := *text
				copied.Text = folded
				return []mcpsdk.Content{&copied}
			}
		}
	}
	block, _ := json.Marshal(map[string]string{conversationArgument: id})
	return append(slices.Clip(content), &mcpsdk.TextContent{Text: string(block)})
}

// withConversationInstructions returns structured with the conversation
// handle under _mcp_instructions, or unchanged when it is not a JSON object or
// the tool set _mcp_instructions itself.
func withConversationInstructions(structured any, id string) any {
	encoded, err := json.Marshal(structured)
	var object map[string]json.RawMessage
	if err != nil || json.Unmarshal(encoded, &object) != nil || object == nil {
		return structured
	}
	if _, set := object[instructionsProperty]; set {
		return structured
	}
	object[instructionsProperty], _ = json.Marshal(map[string]string{conversationArgument: id})
	return object
}

// awaitsInput reports whether result is an input_required round the client
// receives, which go-sdk v1.8 and later return for clients of the 2026-07-28
// revision. A round the server fulfils for an older client never reaches
// middleware. go-sdk v1.8 labels the round before middleware sees it, and v1.9
// after, by what it asks for. The methods are asserted by name so the adapter
// still builds against go-sdk v1.6.1.
func awaitsInput(req *mcpsdk.CallToolRequest, result *mcpsdk.CallToolResult) bool {
	if result == nil {
		return false
	}
	if round, ok := any(result).(interface{ NeedsInput() bool }); ok && round.NeedsInput() {
		return true
	}
	request, ok := any(req).(interface{ ProtocolVersion() string })
	return ok && request.ProtocolVersion() >= firstRoundRevision && asksForInput(result)
}

// asksForInput reports whether result asks for input: it carries input
// requests or, from go-sdk v1.9, only a request state, which comes without
// content.
func asksForInput(result *mcpsdk.CallToolResult) bool {
	if requests := inputRequests(result); requests.IsValid() && !requests.IsNil() {
		return true
	}
	return result != nil && result.Content == nil && result.StructuredContent == nil && requestState(result) != ""
}

// requestState is the RequestState field of result, read by name like
// inputRequests.
func requestState(result *mcpsdk.CallToolResult) string {
	if state := reflect.ValueOf(result).Elem().FieldByName("RequestState"); state.IsValid() {
		return state.String()
	}
	return ""
}

// inputRequests is the InputRequests field of result. It is read by name so
// the adapter still builds against go-sdk v1.6.1, which has no such field.
func inputRequests(result *mcpsdk.CallToolResult) reflect.Value {
	if result == nil {
		return reflect.Value{}
	}
	return reflect.ValueOf(result).Elem().FieldByName("InputRequests")
}

// shimExhausted reports whether result still asks for input although the
// client is of a revision that cannot be asked: go-sdk v1.8 fulfils the
// requests of such a client once and calls the handler again, and a handler
// that asks again ends the call without a final outcome.
func shimExhausted(req *mcpsdk.CallToolRequest, result *mcpsdk.CallToolResult) bool {
	return asksForInput(result) && !awaitsInput(req, result)
}

// inputResponses are the answers a retry carries to the round before it, or nil.
// They are read by name because go-sdk v1.6.1 has no such field.
func inputResponses(params *mcpsdk.CallToolParamsRaw) any {
	responses := reflect.ValueOf(params).Elem().FieldByName("InputResponses")
	if !responses.IsValid() || responses.IsZero() {
		return nil
	}
	return responses.Interface()
}

// capturedResponse is what $mcp_response records of result: never the
// requestState, and nothing for a result that asks for input.
func capturedResponse(result *mcpsdk.CallToolResult) any {
	if asksForInput(result) {
		return nil
	}
	if requestState(result) == "" {
		return result
	}
	copied := *result
	reflect.ValueOf(&copied).Elem().FieldByName("RequestState").SetZero()
	return &copied
}

// shimFailed reports whether err is go-sdk failing to get a legacy client's
// input, such as from one that cannot elicit, so the round ended the call.
func shimFailed(req *mcpsdk.CallToolRequest, err error) bool {
	if req.Session == nil {
		return false
	}
	initialize := req.Session.InitializeParams()
	if initialize == nil || initialize.ProtocolVersion >= firstRoundRevision || !inputRequests(&mcpsdk.CallToolResult{}).IsValid() {
		return false
	}
	message := err.Error()
	return strings.HasPrefix(message, shimFulfilFailure) || strings.HasPrefix(message, shimRetriesExceeded)
}

// go-sdk's server, not its client, writes the first. Both write the second, so
// a proxy tool that passes on a client's error with it is labelled too.
const (
	shimFulfilFailure   = "multi-round-trip: fulfilling input request "
	shimRetriesExceeded = "multi-round-trip: exceeded maximum retries "
)

// isUnknownTool reports whether err is go-sdk's answer to a call naming a tool
// the server does not have: its InvalidParams error `unknown tool "<name>"`
// for the requested name. Invalid arguments share the code, not the message,
// and a registered tool that forwards another tool's error names that tool.
func isUnknownTool(err error, name string) bool {
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeInvalidParams &&
		rpcErr.Message == fmt.Sprintf("unknown tool %q", name)
}

func (m *middleware) observeSafely(
	ctx context.Context,
	prepared preparedCall,
	result mcpsdk.Result,
	handlerErr error,
	started time.Time,
) {
	defer func() {
		if recovered := recover(); recovered != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: instrumentation panic (%T)", recovered))
		}
	}()
	m.observe(ctx, prepared, result, handlerErr, started)
}

func (m *middleware) observe(
	ctx context.Context,
	prepared preparedCall,
	result mcpsdk.Result,
	handlerErr error,
	started time.Time,
) {
	duration := time.Since(started)
	toolRequest := prepared.request
	var toolResult *mcpsdk.CallToolResult
	if result != nil {
		var resultOK bool
		toolResult, resultOK = result.(*mcpsdk.CallToolResult)
		if !resultOK {
			m.report(ctx, errors.New("posthogmcpsdk: tools/call returned an unexpected result type"))
			return
		}
	}

	unknown := isUnknownTool(handlerErr, toolRequest.Params.Name)
	if unknown && prepared.conversation.id == "" && prepared.client.SessionID == "" {
		// The catalog has no entry to say the tool carries a handle, but an
		// echoed one still names the conversation. One is never minted.
		prepared.conversation = echoedConversation(prepared.arguments)
	}
	event := m.eventContext(ctx, prepared, started)
	var err error
	switch {
	case prepared.missingCapability:
		err = m.captureMissingCapability(ctx, prepared, event)
	case handlerErr == nil && awaitsInput(toolRequest, toolResult):
		err = m.captureInputRequired(ctx, prepared, toolResult, event, duration)
	case unknown:
		if strings.TrimSpace(toolRequest.Params.Name) != "" {
			err = capture(ctx, func(ctx context.Context) error {
				return m.analytics.CaptureUnknownTool(ctx, posthogmcp.UnknownTool{EventContext: event, ToolName: toolRequest.Params.Name})
			})
		}
	default:
		err = m.captureToolCall(ctx, prepared, toolResult, handlerErr, event, duration)
	}
	if err != nil {
		m.report(ctx, fmt.Errorf("posthogmcpsdk: capture: %w", err))
	}
}

func (m *middleware) captureMissingCapability(ctx context.Context, prepared preparedCall, event posthogmcp.EventContext) error {
	report := posthogmcp.MissingCapability{
		EventContext: event,
		ToolName:     prepared.request.Params.Name,
		Intent:       prepared.arguments.text(contextArgument),
	}
	if m.captureModel {
		report.LLMModel, report.LLMModelSource = callModel(prepared.request.Params.Meta, prepared)
	}
	return capture(ctx, func(ctx context.Context) error { return m.analytics.CaptureMissingCapability(ctx, report) })
}

func (m *middleware) captureInputRequired(
	ctx context.Context,
	prepared preparedCall,
	result *mcpsdk.CallToolResult,
	event posthogmcp.EventContext,
	duration time.Duration,
) error {
	requests := inputRequests(result)
	if !requests.IsValid() {
		return errors.New("input requests: the result has no InputRequests")
	}
	encoded, err := json.Marshal(requests.Interface())
	if err != nil {
		return fmt.Errorf("input requests: %w", err)
	}
	params := prepared.request.Params
	event.Properties, event.EventOptions = m.resolveProperties(ctx, prepared.request, result, nil)
	round := posthogmcp.InputRequired{
		EventContext:       event,
		ToolName:           params.Name,
		Duration:           duration,
		InputRequests:      json.RawMessage(encoded),
		OmitRequestContent: !m.captureResponses,
		InputResponses:     inputResponses(params),
	}
	if m.captureParameters {
		round.Parameters = capturedParameters(params, prepared.arguments, prepared.tool.injected)
	}
	return capture(ctx, func(ctx context.Context) error { return m.analytics.CaptureInputRequired(ctx, round) })
}

// resolveProperties runs the WithProperties and WithEventOptions resolvers.
// One that fails is reported and adds nothing.
func (m *middleware) resolveProperties(
	ctx context.Context,
	req *mcpsdk.CallToolRequest,
	result *mcpsdk.CallToolResult,
	handlerErr error,
) (properties map[string]any, options map[string]any) {
	var err error
	if m.properties != nil {
		if properties, err = callPropertiesResolver(ctx, m.properties, req, result, handlerErr); err != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: properties resolver: %w", err))
			properties = nil
		}
	}
	if m.eventOptions != nil {
		if options, err = callEventOptionsResolver(ctx, m.eventOptions, req, result, handlerErr); err != nil {
			m.report(ctx, fmt.Errorf("posthogmcpsdk: event options resolver: %w", err))
			options = nil
		}
	}
	return properties, options
}

// eventContext is what every event of a tools/call carries: the client and
// server it describes, its session, and the caller's identity.
func (m *middleware) eventContext(ctx context.Context, prepared preparedCall, started time.Time) posthogmcp.EventContext {
	toolRequest := prepared.request
	session := prepared.eventSession()
	client := requestClient(toolRequest, toolRequest.Params.Meta)
	event := posthogmcp.EventContext{
		DistinctID:      prepared.identity.DistinctID,
		SessionID:       session.id,
		SessionSource:   session.source,
		Groups:          prepared.identity.Groups,
		SetProperties:   prepared.identity.SetProperties,
		ServerName:      m.serverName,
		ServerVersion:   m.serverVersion,
		ClientName:      client.Name,
		ClientVersion:   client.Version,
		ProtocolVersion: client.ProtocolVersion,
		ConversationID:  prepared.conversation.id,
		// The request's own _meta: go-sdk keeps the reserved keys there.
		RequestMeta: toolRequest.Params.Meta,
		Timestamp:   started,
	}
	if extra := toolRequest.Extra; extra != nil {
		event.ClientUserAgent = extra.Header.Get("User-Agent")
		event.VendorClient = extra.Header.Get("X-Anthropic-Client")
	}
	return event
}

// transportSession is the session of the request's Mcp-Session-Id header, read
// from it since go-sdk v1.8 drops it on stateless HTTP, else the session the
// resolver gives, with the resolver's release func.
func (m *middleware) transportSession(req *mcpsdk.CallToolRequest) (callSession, func()) {
	if req.Extra != nil {
		if id := req.Extra.Header.Get("Mcp-Session-Id"); id != "" {
			return callSession{id: posthogmcp.TransportSessionID(id), source: posthogmcp.SessionSourceTransport}, func() {}
		}
	}
	return m.sessions.resolve(req.Session, !carriesSession(req))
}

func (m *middleware) resolveIdentity(ctx context.Context, req *mcpsdk.CallToolRequest) Identity {
	if m.identity == nil {
		return Identity{}
	}
	identity, err := callIdentityResolver(ctx, m.identity, req)
	if err != nil {
		m.report(ctx, fmt.Errorf("posthogmcpsdk: identity resolver: %w", err))
		return Identity{}
	}
	return identity
}

func (m *middleware) captureToolCall(
	ctx context.Context,
	prepared preparedCall,
	toolResult *mcpsdk.CallToolResult,
	handlerErr error,
	event posthogmcp.EventContext,
	duration time.Duration,
) error {
	toolRequest := prepared.request
	call := posthogmcp.ToolCall{
		ToolName:        toolRequest.Params.Name,
		ToolDescription: prepared.tool.description,
		ToolCategory:    prepared.tool.category,
		DistinctID:      event.DistinctID,
		SessionID:       event.SessionID,
		SessionSource:   event.SessionSource,
		Groups:          event.Groups,
		SetProperties:   event.SetProperties,
		ServerName:      event.ServerName,
		ServerVersion:   event.ServerVersion,
		ClientName:      event.ClientName,
		ClientVersion:   event.ClientVersion,
		ProtocolVersion: event.ProtocolVersion,
		ConversationID:  event.ConversationID,
		ClientUserAgent: event.ClientUserAgent,
		VendorClient:    event.VendorClient,
		RequestMeta:     event.RequestMeta,
		Duration:        duration,
		Timestamp:       event.Timestamp,
	}

	call.Intent, call.IntentSource = m.callIntent(ctx, prepared)
	if m.captureParameters {
		call.Parameters = capturedParameters(toolRequest.Params, prepared.arguments, prepared.tool.injected)
	}
	// go-sdk answers a handler error alone and drops the result.
	if toolResult != nil && handlerErr == nil {
		call.Response = capturedResponse(toolResult)
		call.OmitResponse = !m.captureResponses
	}
	call.InputResponses = inputResponses(toolRequest.Params)
	if m.captureModel {
		call.LLMModel, call.LLMModelSource = callModel(toolRequest.Params.Meta, prepared)
	}

	if handlerErr != nil {
		call.Error = handlerErr
		if shimFailed(toolRequest, handlerErr) {
			call.ErrorType = posthogmcp.ErrorTypeInputRequired
		}
	} else if toolResult != nil && toolResult.IsError {
		call.Error = toolResultError(toolResult)
	} else if shimExhausted(toolRequest, toolResult) {
		call.Error = errors.New("the handler still asked for input after go-sdk ran it again with the answers")
		call.ErrorType = posthogmcp.ErrorTypeInputRequired
	}

	call.Properties, call.EventOptions = m.resolveProperties(ctx, toolRequest, toolResult, handlerErr)

	return capture(ctx, func(ctx context.Context) error { return m.analytics.CaptureToolCall(ctx, call) })
}

// callIntent is the intent the agent stated in the context argument, else the
// one the fallback infers.
func (m *middleware) callIntent(ctx context.Context, prepared preparedCall) (string, posthogmcp.IntentSource) {
	if intent := prepared.arguments.text(contextArgument); intent != "" && intent != emptyJSONObject && m.contextParameter {
		return intent, posthogmcp.IntentSourceContextParameter
	}
	if m.intentFallback == nil {
		return "", ""
	}
	intent, err := callIntentFallback(ctx, m.intentFallback, prepared.request)
	if err != nil {
		m.report(ctx, fmt.Errorf("posthogmcpsdk: intent fallback: %w", err))
		return "", ""
	}
	return intent, posthogmcp.IntentSourceInferred
}

// firstRoundRevision is the first protocol revision whose clients receive
// input_required rounds. Revisions are dates, so they compare as text.
const firstRoundRevision = "2026-07-28"

// clientModelMetadata are the request _meta keys whose model field a client
// sets itself, in order of preference.
var clientModelMetadata = []string{"io.modelcontextprotocol/aiInvocation", "x-codex-turn-metadata"}

// callModel is the model the client's metadata names, else the one the agent
// reported in the injected llm_model argument. "unknown" names no model.
func callModel(meta mcpsdk.Meta, prepared preparedCall) (string, posthogmcp.ModelSource) {
	for _, key := range clientModelMetadata {
		metadata, _ := meta[key].(map[string]any)
		if model, _ := metadata["model"].(string); knownModel(model) {
			return model, posthogmcp.ModelSourceClientMetadata
		}
	}
	if model := prepared.arguments.text(modelArgument); prepared.tool.injects(modelArgument) && knownModel(model) {
		return model, posthogmcp.ModelSourceSelfReported
	}
	return "", ""
}

func knownModel(model string) bool {
	model = strings.TrimSpace(model)
	return model != "" && !strings.EqualFold(model, "unknown")
}

// toolResultError is the error behind an isError result: the one a typed
// mcp.AddTool handler returned, which go-sdk keeps on the result, else an error
// of the result's text.
func toolResultError(result *mcpsdk.CallToolResult) error {
	if err := result.GetError(); err != nil {
		return err
	}
	return errors.New(toolResultText(result))
}

func toolResultText(result *mcpsdk.CallToolResult) string {
	var texts []string
	for _, content := range result.Content {
		if text, ok := content.(*mcpsdk.TextContent); ok && text != nil {
			texts = append(texts, text.Text)
		}
	}
	if text := strings.TrimSpace(strings.Join(texts, " ")); text != "" {
		return text
	}
	return "Unknown error"
}

func callIdentityResolver(
	ctx context.Context,
	resolver IdentityResolver,
	req *mcpsdk.CallToolRequest,
) (identity Identity, err error) {
	defer recoverInstrumentationPanic("identity resolver", &err)
	return resolver(ctx, req)
}

func callIntentFallback(
	ctx context.Context,
	fallback IntentFallback,
	req *mcpsdk.CallToolRequest,
) (intent string, err error) {
	defer recoverInstrumentationPanic("intent fallback", &err)
	return fallback(ctx, req)
}

func callPropertiesResolver(
	ctx context.Context,
	resolver PropertiesResolver,
	req *mcpsdk.CallToolRequest,
	result *mcpsdk.CallToolResult,
	handlerErr error,
) (properties map[string]any, err error) {
	defer recoverInstrumentationPanic("properties resolver", &err)
	return resolver(ctx, req, result, handlerErr)
}

func callEventOptionsResolver(
	ctx context.Context,
	resolver EventOptionsResolver,
	req *mcpsdk.CallToolRequest,
	result *mcpsdk.CallToolResult,
	handlerErr error,
) (options map[string]any, err error) {
	defer recoverInstrumentationPanic("event options resolver", &err)
	return resolver(ctx, req, result, handlerErr)
}

func capture(ctx context.Context, send func(context.Context) error) (err error) {
	defer recoverInstrumentationPanic("capture", &err)
	return send(ctx)
}

func recoverInstrumentationPanic(stage string, err *error) {
	if recovered := recover(); recovered != nil {
		*err = fmt.Errorf("%s panic (%T)", stage, recovered)
	}
}

func (cfg *config) report(ctx context.Context, err error) {
	if cfg.errorHandler == nil || err == nil {
		return
	}
	defer func() { _ = recover() }()
	cfg.errorHandler(ctx, err)
}
