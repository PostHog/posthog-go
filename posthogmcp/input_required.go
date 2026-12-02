package posthogmcp

import (
	"encoding/json"
	"sort"

	posthog "github.com/posthog/posthog-go/v2"
)

const (
	maxInputEntries    = 100
	methodElicitation  = "elicitation/create"
	shrunkRequestBytes = 1_024
)

// inputEntry is one request or answer of a round, under the id the server gave it.
type inputEntry struct {
	id  string
	raw json.RawMessage
}

// inputRequest is a request as the client receives it, without _meta or task.
type inputRequest struct {
	id    string
	value map[string]any
}

// readInputEntries returns the first entries, by id, of a JSON object: an MCP
// SDK's map, a decoded object, or raw JSON. Anything else has no entries.
func readInputEntries(value any) (entries []inputEntry, size int) {
	if value == nil {
		return nil, 0
	}
	data, err := encodePayload(value)
	if err != nil || len(data) > maxRedactBytes {
		return nil, 0
	}
	object := decodeRawObject(data)
	for id, raw := range object {
		entries = append(entries, inputEntry{id: id, raw: raw})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].id < entries[j].id })
	return entries[:min(len(entries), maxInputEntries)], len(data)
}

// decodeRawObject is nil unless data is a JSON object.
func decodeRawObject(data json.RawMessage) map[string]json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil {
		return nil
	}
	return object
}

func decodeRawString(data json.RawMessage) (string, bool) {
	var value any
	if json.Unmarshal(data, &value) != nil {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

// readInputRequests reads a round's input requests. Requests too large to
// process keep only what requestKind keeps.
func readInputRequests(value any, omitContent bool) []inputRequest {
	entries, size := readInputEntries(value)
	omitContent = omitContent || size > maxNormalizeBytes
	requests := make([]inputRequest, 0, len(entries))
	for _, entry := range entries {
		request := readInputRequest(entry.raw, omitContent)
		if omitContent {
			request = requestKind(request)
		}
		requests = append(requests, inputRequest{id: entry.id, value: request})
	}
	return requests
}

func readInputRequest(raw json.RawMessage, omitContent bool) map[string]any {
	fields := decodeRawObject(raw)
	request := map[string]any{}
	if method, ok := decodeRawString(fields["method"]); ok {
		request["method"] = method
	}
	rawParams := decodeRawObject(fields["params"])
	if rawParams == nil {
		return request
	}
	params := make(map[string]any, len(rawParams))
	for name, value := range rawParams {
		if name == "_meta" || name == "task" || (omitContent && name != "mode" && name != "elicitationId") {
			continue
		}
		if decoded, err := decodeJSON(value); err == nil {
			params[name] = decoded
		}
	}
	request["params"] = params
	return request
}

// requestKind is what kind of input a request asks for, without its content:
// its method and, for an elicitation, its mode and elicitationId.
func requestKind(request map[string]any) map[string]any {
	kind := map[string]any{}
	if method, ok := request["method"]; ok {
		kind["method"] = method
	}
	params, _ := request["params"].(map[string]any)
	if kind["method"] != methodElicitation {
		return kind
	}
	kept := map[string]any{}
	for _, name := range []string{"mode", "elicitationId"} {
		if text, ok := params[name].(string); ok {
			kept[name] = text
		}
	}
	if len(kept) > 0 {
		kind["params"] = kept
	}
	return kind
}

// inputRequestMethods is each request's method, redacted whole before it is
// cut: a cut that drops a URL's `@` hides the password before it.
func inputRequestMethods(requests []inputRequest) []string {
	methods := make([]string, 0, len(requests))
	for _, request := range requests {
		if method, ok := request.value["method"].(string); ok {
			methods = append(methods, method)
		}
	}
	return boundInputRequestMethods(methods)
}

func boundInputRequestMethods(methods []string) []string {
	bounded := make([]string, 0, min(len(methods), maxInputEntries))
	for _, method := range methods[:min(len(methods), maxInputEntries)] {
		bounded = append(bounded, truncateUTF8(sanitizeString(method), maxMetadataBytes))
	}
	return bounded
}

func capturedInputRequests(requests []inputRequest) map[string]any {
	captured := make(map[string]any, len(requests))
	for _, request := range requests {
		setCapturedEntry(captured, request.id, sanitizeInputRequest(request.value))
	}
	return truncateValue(captured).(map[string]any)
}

// sanitizeInputRequest redacts a request like a response, and its message as
// free text too, because a server often writes the user's own details into its
// question. The message is sanitized as received: the URL pass percent-encodes
// the `@` the email pattern needs.
func sanitizeInputRequest(request map[string]any) map[string]any {
	params, _ := request["params"].(map[string]any)
	message, hasMessage := params["message"].(string)
	if hasMessage {
		delete(params, "message")
	}
	sanitized, _ := sanitizeKeyedValue(request).(map[string]any)
	if hasMessage {
		sanitized["params"].(map[string]any)["message"] = boundedFreeText(message, maxStringBytes)
	}
	return sanitized
}

// capturedInputResponses is what the user chose for each request: an
// elicitation's action, never what they answered. It is nil without answers.
func capturedInputResponses(value any) map[string]any {
	entries, _ := readInputEntries(value)
	if len(entries) == 0 {
		return nil
	}
	captured := make(map[string]any, len(entries))
	for _, entry := range entries {
		choice := map[string]any{}
		if action, ok := decodeRawString(decodeRawObject(entry.raw)["action"]); ok {
			choice["action"] = boundedFreeText(action, maxMetadataBytes)
		}
		setCapturedEntry(captured, entry.id, choice)
	}
	return captured
}

// setCapturedEntry adds an entry under its redacted id. Entries arrive in the
// order of their ids, and the first to take a redacted id keeps it. An id such
// as "password" names a question, not a credential, so its entry stays.
func setCapturedEntry(captured map[string]any, id string, value map[string]any) {
	key := sanitizeObjectKey(id)
	if _, taken := captured[key]; !taken {
		captured[key] = value
	}
}

// An optionalStage is one attempt to fit an optional event in maxEventBytes.
// What it shrinks stays shrunk in the stages after it.
type optionalStage struct {
	shrink     func(posthog.Properties)
	dropCustom bool
	dropSet    bool
}

var optionalStages = []optionalStage{
	{},
	{dropCustom: true},
	{dropCustom: true, dropSet: true},
}

// inputRequiredStages shrinks the payloads, parameters first, before it drops
// custom properties, as a tool call does. $mcp_input_requests is required, so
// it is emptied only when nothing else is left.
var inputRequiredStages = func() []optionalStage {
	stages := []optionalStage{{}}
	for depth := maxDepth - 1; depth >= 1; depth-- {
		depth := depth
		stages = append(stages, optionalStage{shrink: func(properties posthog.Properties) {
			limitProperty(properties, propertyParameters, true, depth)
		}})
	}
	return append(stages,
		optionalStage{shrink: func(properties posthog.Properties) { delete(properties, propertyParameters) }},
		optionalStage{shrink: shrinkInputRequests(func(request map[string]any) any { return cutStrings(request, shrunkRequestBytes) })},
		optionalStage{shrink: shrinkInputRequests(func(request map[string]any) any { return cutStrings(requestKind(request), maxMetadataBytes) })},
		optionalStage{dropCustom: true},
		optionalStage{dropCustom: true, dropSet: true},
		optionalStage{dropCustom: true, dropSet: true, shrink: func(properties posthog.Properties) {
			properties[propertyInputRequests] = map[string]any{}
			delete(properties, propertyInputResponses)
		}},
	)
}()

func shrinkInputRequests(shrink func(map[string]any) any) func(posthog.Properties) {
	return func(properties posthog.Properties) {
		requests, _ := properties[propertyInputRequests].(map[string]any)
		shrunk := make(map[string]any, len(requests))
		for id, request := range requests {
			shrunk[id] = request
			if object, ok := request.(map[string]any); ok {
				shrunk[id] = shrink(object)
			}
		}
		properties[propertyInputRequests] = shrunk
	}
}

// cutStrings cuts every string in value to limit bytes.
func cutStrings(value any, limit int) any {
	switch value := value.(type) {
	case string:
		return truncateUTF8(value, limit)
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = cutStrings(item, limit)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, item := range value {
			result[key] = cutStrings(item, limit)
		}
		return result
	default:
		return value
	}
}
