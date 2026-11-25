package posthogmcpgo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/posthog/posthog-go/v2/posthogmcp"
)

// Instrument returns a server option that adds PostHog tool-call analytics to
// an mcp-go server. It installs a tool filter that advertises the analytics
// arguments on listed tools, a tool handler middleware that removes them from
// calls before the handler, and call hooks that capture each call with the
// result the client receives, including calls rejected by input or output
// schema validation. The hooks are added to the server's existing hooks, so
// pass Instrument after server.WithHooks: a WithHooks given later replaces
// them, and the middleware then captures calls instead, without validation
// failures. Middleware runs in the order its options are given, outermost
// first, so middleware given before Instrument sees the analytics arguments
// and middleware given after it does not. It panics if analytics is nil.
func Instrument(analytics *posthogmcp.Analytics, opts ...Option) server.ServerOption {
	if analytics == nil {
		panic("posthogmcpgo: analytics must not be nil")
	}
	cfg := defaultConfig(analytics)
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return func(s *server.MCPServer) {
		in := &instrumentation{
			config:    cfg,
			server:    s,
			inject:    cfg.injectedArguments(),
			sessions:  newSessionResolver(),
			protocols: newProtocolVersions(),
			calls:     newCallsInFlight(),
		}
		server.WithToolFilter(in.advertise)(s)
		server.WithToolHandlerMiddleware(in.middleware)(s)
		in.hooks = s.GetHooks()
		if in.hooks == nil {
			in.hooks = &server.Hooks{}
			server.WithHooks(in.hooks)(s)
		}
		in.hooks.AddAfterInitialize(in.initialized)
		in.hooks.AddAfterListTools(in.listed)
		in.hooks.AddOnUnregisterSession(in.unregistered)
		in.hooks.AddBeforeCallTool(in.beforeCall)
		in.hooks.AddAfterCallTool(in.afterCall)
		in.hooks.AddOnError(in.callFailed)
	}
}

type instrumentation struct {
	*config
	server    *server.MCPServer
	hooks     *server.Hooks
	inject    []analyticsArgument
	sessions  *sessionResolver
	protocols *protocolVersions
	calls     *callsInFlight
	// hooksReplaced reports once that the server's hooks are no longer the
	// ones Instrument added to.
	hooksReplaced sync.Once
}

// advertise runs as a tool filter on tools/list and on each tools/call, where
// mcp-go only checks that the called tool's name survives it. Task tools,
// whose calls never run tool handler middleware, are listed unchanged.
func (in *instrumentation) advertise(ctx context.Context, tools []mcp.Tool) (advertised []mcp.Tool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			in.report(ctx, fmt.Errorf("posthogmcpgo: tool filter panic (%T)", recovered))
			advertised = tools
		}
	}()
	advertised = make([]mcp.Tool, len(tools))
	registered := in.registeredTools(ctx)
	for i, tool := range tools {
		advertised[i] = tool
		if _, wrapped := registered(tool.Name); wrapped {
			advertised[i], _ = present(tool, in.inject)
		}
	}
	return advertised
}

func (in *instrumentation) middleware(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		dispatch := in.strip(ctx, req)
		if in.runsAsTask(ctx, req) {
			return next(ctx, dispatch)
		}
		if !in.capturesInMiddleware(ctx) {
			started, ok := in.calls.startOf(arrivalOf(ctx, req))
			if !ok {
				return next(ctx, dispatch)
			}
			defer started.end()
			started.asked.Store(false)
			result, err := next(started.scoped(ctx), dispatch)
			started.asked.Store(err == nil && asksForInput(result))
			return started.deliver(result, err), err
		}
		tool, _ := in.registeredTool(ctx, req.Params.Name)
		started := in.startCall(ctx, tool, req)
		defer started.end()
		result, err := next(started.scoped(ctx), dispatch)
		result = started.deliver(result, err)
		in.observe(ctx, req, result, err, started)
		return result, err
	}
}

// strip returns req without the analytics arguments the called tool was
// advertised with.
func (in *instrumentation) strip(ctx context.Context, req mcp.CallToolRequest) (dispatch mcp.CallToolRequest) {
	defer func() {
		if recovered := recover(); recovered != nil {
			in.report(ctx, fmt.Errorf("posthogmcpgo: tools/call preparation panic (%T)", recovered))
			dispatch = req
		}
	}()
	tool, _ := in.registeredTool(ctx, req.Params.Name)
	_, info := present(tool, in.inject)
	arguments := parseArguments(rawArguments(req.Params))
	if !arguments.hasAny(info.injected) {
		return req
	}
	dispatch, err := withoutArguments(req, arguments, info.injected)
	if err != nil {
		in.report(ctx, fmt.Errorf("posthogmcpgo: remove analytics arguments: %w", err))
		return req
	}
	return dispatch
}

// capturesInMiddleware is whether the middleware, rather than the call hooks,
// captures this call, which is when the server's hooks were replaced after
// Instrument added to them.
func (in *instrumentation) capturesInMiddleware(ctx context.Context) bool {
	if in.server.GetHooks() == in.hooks {
		return false
	}
	in.hooksReplaced.Do(func() {
		in.report(ctx, errors.New("posthogmcpgo: server.WithHooks replaced the hooks Instrument added to; "+
			"pass Instrument after server.WithHooks. Capturing tool calls in middleware, without validation failures"))
	})
	return true
}

// runsAsTask mirrors mcp-go's choice to run a tools/call as a task. mcp-go
// answers such a call with the task, and the task's outcome is not observable
// here, so it is never captured.
func (in *instrumentation) runsAsTask(ctx context.Context, req mcp.CallToolRequest) bool {
	tool, _ := in.registeredTool(ctx, req.Params.Name)
	return req.Params.Task != nil && tool.Execution != nil &&
		(tool.Execution.TaskSupport == mcp.TaskSupportOptional || tool.Execution.TaskSupport == mcp.TaskSupportRequired)
}

// registeredTool is the tool a call reaches through tool handler middleware:
// the session's own tool of that name, else the server's, as mcp-go resolves
// it. Task tools are not among them.
func (in *instrumentation) registeredTool(ctx context.Context, name string) (mcp.Tool, bool) {
	return in.registeredTools(ctx)(name)
}

// registeredTools returns registeredTool for many names, copying the session's
// tools once.
func (in *instrumentation) registeredTools(ctx context.Context) func(name string) (mcp.Tool, bool) {
	var sessionTools map[string]server.ServerTool
	if session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithTools); ok {
		sessionTools = session.GetSessionTools()
	}
	return func(name string) (mcp.Tool, bool) {
		if tool, ok := sessionTools[name]; ok {
			return tool.Tool, true
		}
		if tool := in.server.GetTool(name); tool != nil {
			return tool.Tool, true
		}
		return mcp.Tool{}, false
	}
}

// ours is whether a hook fired for this server's request. Servers can share
// one *server.Hooks, and each instrumented server adds its hooks to it.
func (in *instrumentation) ours(ctx context.Context) bool {
	return server.ServerFromContext(ctx) == in.server
}

// listed leaves conversation_id out of a handle-free client's listing, which
// names the conversation in _meta instead.
func (in *instrumentation) listed(ctx context.Context, _ any, req *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
	defer in.recoverHook(ctx, "after tools/list")
	if !in.conversationID || !in.ours(ctx) || req == nil || result == nil {
		return
	}
	var meta map[string]any
	if req.Params.Meta != nil {
		meta = req.Params.Meta.AdditionalFields
	}
	client := in.requestClient(server.ClientSessionFromContext(ctx), req.Header, meta)
	if !posthogmcp.ReadClientConversation(req.Header.Get("User-Agent"), client.Name, nil).HandleFree {
		return
	}
	registered := in.registeredTools(ctx)
	for i, tool := range result.Tools {
		original, _ := registered(tool.Name)
		if _, info := present(original, in.inject); info.injects(conversationArgument) {
			result.Tools[i] = withoutConversationArgument(tool)
		}
	}
}

func (in *instrumentation) initialized(ctx context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
	defer in.recoverHook(ctx, "after initialize")
	if result != nil && in.ours(ctx) {
		in.protocols.record(server.ClientSessionFromContext(ctx), result.ProtocolVersion)
	}
}

func (in *instrumentation) unregistered(ctx context.Context, session server.ClientSession) {
	defer in.recoverHook(ctx, "unregister session")
	in.protocols.forget(session)
	in.sessions.forget(session)
}

// beforeCall starts tracking a call to a tool the middleware wraps, so calls to
// unknown tools and task tools are never captured. A call run as a task is
// tracked until mcp-go answers it: an error, such as a tool filter's denial
// before any task exists, is captured, and the task it creates is not.
func (in *instrumentation) beforeCall(ctx context.Context, _ any, req *mcp.CallToolRequest) {
	defer in.recoverHook(ctx, "before tools/call")
	if !in.ours(ctx) {
		return
	}
	if tool, wrapped := in.registeredTool(ctx, req.Params.Name); wrapped {
		in.calls.start(req, arrivalOf(ctx, *req), in.startCall(ctx, tool, *req))
	}
}

// startCall records what capture needs from a call to tool as it arrives.
func (in *instrumentation) startCall(ctx context.Context, tool mcp.Tool, req mcp.CallToolRequest) callStart {
	session := server.ClientSessionFromContext(ctx)
	now := time.Now()
	_, info := present(tool, in.inject)
	resolved, entry := in.sessions.resolve(session, in.now())
	call := newCallStart(func() { in.sessions.finish(entry, in.now()) })
	call.at = now
	call.session = resolved
	call.identity = in.resolveIdentity(ctx, req)
	call.tool = info
	var meta map[string]any
	if req.Params.Meta != nil {
		meta = req.Params.Meta.AdditionalFields
	}
	call.client = in.requestClient(session, req.Header, meta)
	client := posthogmcp.ReadClientConversation(req.Header.Get("User-Agent"), call.client.Name, meta)
	if client.SessionID != "" {
		call.session = callSession{id: client.SessionID, source: posthogmcp.SessionSourceClientMetadata}
	}
	if info.injects(conversationArgument) {
		call.conversation = resolveConversation(session, parseArguments(rawArguments(req.Params)), client)
	}
	return call
}

// resolveConversation keeps an echoed handle only if it is UUIDv7-shaped,
// since its derived $session_id would otherwise merge every caller that
// invents the same string. Without one, a call on no transport session gets a
// new handle, unless its client sends its own conversation id on every call. A
// client's conversation id outranks any handle.
func resolveConversation(session server.ClientSession, arguments toolArguments, client posthogmcp.ClientConversation) conversation {
	if client.SessionID != "" {
		return conversation{}
	}
	if echoed := arguments.text(conversationArgument); posthogmcp.ConversationSessionID(echoed) != "" {
		return conversation{id: strings.ToLower(echoed)}
	}
	if carriesSession(session) || client.HandleFree {
		return conversation{}
	}
	return conversation{id: uuid.Must(uuid.NewV7()).String(), minted: true}
}

// requestClient is the client req identifies: from its _meta, a replayed
// session token, or the initialize of a session that made it, which mcp-go
// binds to one client.
func (in *instrumentation) requestClient(session server.ClientSession, header http.Header, meta map[string]any) posthogmcp.Client {
	token, _ := posthogmcp.ReadSessionToken(header.Get("Mcp-Session-Id"))
	initialize := posthogmcp.Client{ProtocolVersion: in.protocols.of(session)}
	if session, ok := session.(server.SessionWithClientInfo); ok {
		info := session.GetClientInfo()
		initialize.Name, initialize.Version = info.Name, info.Version
	}
	return posthogmcp.ResolveClient(meta, header.Get("Mcp-Protocol-Version"), token, initialize)
}

func (in *instrumentation) resolveIdentity(ctx context.Context, req mcp.CallToolRequest) Identity {
	if in.identity == nil {
		return Identity{}
	}
	identity, err := callIdentityResolver(ctx, in.identity, req)
	if err != nil {
		in.report(ctx, fmt.Errorf("posthogmcpgo: identity resolver: %w", err))
		return Identity{}
	}
	return identity
}

// afterCall captures a call with the result mcp-go sends, after input and
// output schema validation.
func (in *instrumentation) afterCall(ctx context.Context, _ any, req *mcp.CallToolRequest, result any) {
	defer in.recoverHook(ctx, "after tools/call")
	started, ok := in.calls.finish(req)
	if ok {
		started.end()
	}
	if toolResult, isToolResult := result.(*mcp.CallToolResult); ok && isToolResult {
		in.observe(ctx, *req, toolResult, nil, started)
	}
}

// callFailed captures a tools/call answered with a JSON-RPC error, such as a
// handler's returned error. A call to an unknown tool never started one, as
// in posthogmcpsdk, and neither did a request mcp-go cannot parse.
func (in *instrumentation) callFailed(ctx context.Context, _ any, method mcp.MCPMethod, message any, err error) {
	defer in.recoverHook(ctx, "tools/call error")
	req, isCall := message.(*mcp.CallToolRequest)
	if method != mcp.MethodToolsCall || !isCall {
		return
	}
	started, ok := in.calls.finish(req)
	if ok {
		started.end()
		// mcp-go wraps the handler's error in its own request error.
		if handlerErr := errors.Unwrap(err); handlerErr != nil {
			err = handlerErr
		}
		in.observe(ctx, *req, nil, err, started)
	}
}

func (in *instrumentation) recoverHook(ctx context.Context, hook string) {
	if recovered := recover(); recovered != nil {
		in.report(ctx, fmt.Errorf("posthogmcpgo: %s hook panic (%T)", hook, recovered))
	}
}

// observe captures a call. req is the request as the client sent it,
// including the analytics arguments.
func (in *instrumentation) observe(
	ctx context.Context,
	req mcp.CallToolRequest,
	result *mcp.CallToolResult,
	handlerErr error,
	started callStart,
) {
	defer func() {
		if recovered := recover(); recovered != nil {
			in.report(ctx, fmt.Errorf("posthogmcpgo: instrumentation panic (%T)", recovered))
		}
	}()
	if err := in.captureCall(ctx, req, result, handlerErr, started); err != nil {
		in.report(ctx, fmt.Errorf("posthogmcpgo: capture: %w", err))
	}
}

// captureCall captures a call that ended, or the input_required round that
// answered it.
func (in *instrumentation) captureCall(
	ctx context.Context,
	req mcp.CallToolRequest,
	result *mcp.CallToolResult,
	handlerErr error,
	started callStart,
) error {
	round := handlerErr == nil && asksForInput(result)
	if round && !receivesRounds(ctx, req) {
		// Only middleware sees this: mcp-go gets the input and runs the handler
		// again, and the hooks see one call.
		return nil
	}
	info := started.tool
	raw := rawArguments(req.Params)
	arguments := parseArguments(raw)
	call := posthogmcp.ToolCall{
		ToolName:        req.Params.Name,
		ToolDescription: info.description,
		ToolCategory:    info.category,
		DistinctID:      started.identity.DistinctID,
		SessionID:       started.session.id,
		SessionSource:   started.session.source,
		ConversationID:  started.handle(),
		Groups:          started.identity.Groups,
		SetProperties:   started.identity.SetProperties,
		ServerName:      in.serverName,
		ServerVersion:   in.serverVersion,
		ClientName:      started.client.Name,
		ClientVersion:   started.client.Version,
		ProtocolVersion: started.client.ProtocolVersion,
		ClientUserAgent: req.Header.Get("User-Agent"),
		VendorClient:    req.Header.Get("X-Anthropic-Client"),
		Duration:        time.Since(started.at),
		Timestamp:       started.at,
	}
	if req.Params.Meta != nil {
		// mcp-go keeps every _meta key but progressToken here, reserved ones included.
		call.RequestMeta = req.Params.Meta.AdditionalFields
	}

	if intent := arguments.text(contextArgument); info.injects(contextArgument) && intent != "" && intent != emptyJSONObject {
		call.Intent, call.IntentSource = intent, posthogmcp.IntentSourceContextParameter
	}
	if in.captureParameters {
		call.Parameters = capturedParameters(req.Params.Name, raw, arguments, info.injected)
	}
	// mcp-go answers a handler error alone and drops the result.
	if in.captureResponses && result != nil && handlerErr == nil {
		call.Response = capturedResponse(withoutDeliveredHandle(result, started))
	}
	call.InputResponses = inputResponses(ctx, req)
	if in.captureModel {
		call.LLMModel, call.LLMModelSource = callModel(req.Params.Meta, arguments, info)
	}

	if handlerErr != nil {
		call.Error = handlerErr
		if started.asked.Load() {
			call.ErrorType = posthogmcp.ErrorTypeInputRequired
		}
	} else if result != nil && result.IsError {
		call.Error = errors.New(toolResultText(result))
	}

	if in.properties != nil {
		properties, err := callPropertiesResolver(ctx, in.properties, req, result, handlerErr)
		if err != nil {
			in.report(ctx, fmt.Errorf("posthogmcpgo: properties resolver: %w", err))
		} else {
			call.Properties = properties
		}
	}
	if in.eventOptions != nil {
		options, err := callEventOptionsResolver(ctx, in.eventOptions, req, result, handlerErr)
		if err != nil {
			in.report(ctx, fmt.Errorf("posthogmcpgo: event options resolver: %w", err))
		} else {
			call.EventOptions = options
		}
	}

	if round {
		return in.captureInputRequired(ctx, result, call)
	}
	return capture(ctx, func(ctx context.Context) error { return in.analytics.CaptureToolCall(ctx, call) })
}

// clientModelMetadata are the request _meta keys whose model field a client
// sets itself, in order of preference.
var clientModelMetadata = []string{"io.modelcontextprotocol/aiInvocation", "x-codex-turn-metadata"}

// callModel is the model the client's metadata names, else the one the agent
// reported in the injected llm_model argument. "unknown" names no model.
func callModel(meta *mcp.Meta, arguments toolArguments, tool toolInfo) (string, posthogmcp.ModelSource) {
	if meta != nil {
		for _, key := range clientModelMetadata {
			metadata, _ := meta.AdditionalFields[key].(map[string]any)
			if model, _ := metadata["model"].(string); knownModel(model) {
				return model, posthogmcp.ModelSourceClientMetadata
			}
		}
	}
	if model := arguments.text(modelArgument); tool.injects(modelArgument) && knownModel(model) {
		return model, posthogmcp.ModelSourceSelfReported
	}
	return "", ""
}

func (info toolInfo) injects(argument string) bool {
	return slices.Contains(info.injected, argument)
}

func knownModel(model string) bool {
	model = strings.TrimSpace(model)
	return model != "" && !strings.EqualFold(model, "unknown")
}

func toolResultText(result *mcp.CallToolResult) string {
	var texts []string
	for _, content := range result.Content {
		if text, ok := mcp.AsTextContent(content); ok {
			texts = append(texts, text.Text)
		}
	}
	if text := strings.TrimSpace(strings.Join(texts, " ")); text != "" {
		return text
	}
	return "Unknown error"
}

func callIdentityResolver(ctx context.Context, resolver IdentityResolver, req mcp.CallToolRequest) (identity Identity, err error) {
	defer recoverInstrumentationPanic("identity resolver", &err)
	return resolver(ctx, req)
}

func callPropertiesResolver(
	ctx context.Context,
	resolver PropertiesResolver,
	req mcp.CallToolRequest,
	result *mcp.CallToolResult,
	handlerErr error,
) (properties map[string]any, err error) {
	defer recoverInstrumentationPanic("properties resolver", &err)
	return resolver(ctx, req, result, handlerErr)
}

func capture(ctx context.Context, send func(context.Context) error) (err error) {
	defer recoverInstrumentationPanic("capture", &err)
	return send(ctx)
}

func callEventOptionsResolver(
	ctx context.Context,
	resolver EventOptionsResolver,
	req mcp.CallToolRequest,
	result *mcp.CallToolResult,
	handlerErr error,
) (options map[string]any, err error) {
	defer recoverInstrumentationPanic("event options resolver", &err)
	return resolver(ctx, req, result, handlerErr)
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

// withoutDeliveredHandle is result as the tool returned it, without the
// handle block the instrumentation appended.
func withoutDeliveredHandle(result *mcp.CallToolResult, started callStart) *mcp.CallToolResult {
	if !started.conversation.minted || !started.delivered.Load() || len(result.Content) == 0 {
		return result
	}
	returned := *result
	returned.Content = result.Content[:len(result.Content)-1]
	return &returned
}
