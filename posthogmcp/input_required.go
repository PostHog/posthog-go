package posthogmcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	posthog "github.com/posthog/posthog-go/v2"
)

const (
	maxInputEntries = 100
	maxInputName    = 256
	maxInputMessage = 2_048
	// minInputName is what an event too large for anything more keeps of each id
	// and method.
	minInputName = 32

	resultTypeInputRequired = "input_required"

	methodElicitation = "elicitation/create"
	actionAccept      = "accept"
	actionDecline     = "decline"
	actionCancel      = "cancel"
)

// namedSchemaMaps are the JSON schema keywords whose keys are names the server
// chose, not keywords.
var namedSchemaMaps = map[string]bool{
	"properties": true, "patternProperties": true, "dependentSchemas": true, "$defs": true, "definitions": true,
}

// inputEntry is one request or answer of a round, under the id the server gave it.
// kind is set instead of raw for a request whose kind was read without encoding it.
type inputEntry struct {
	id   string
	raw  json.RawMessage
	kind map[string]any
}

// inputRequest is an elicitation as the client receives it, without _meta, task,
// or the values a form comes pre-filled with, and only the method of any other
// request.
type inputRequest struct {
	id    string
	value map[string]any
}

// readInputEntries returns the first entries, by id, of a JSON object: an MCP
// SDK's map, a decoded object, or raw JSON, and whether value is one.
func readInputEntries(value any) (entries []inputEntry, isObject bool) {
	if object := reflect.ValueOf(value); isPlainMap(object) {
		return readMapEntries(object), !object.IsNil()
	}
	data, err := encodePayload(value)
	if err != nil || len(data) > maxRedactBytes {
		return nil, false
	}
	object := decodeRawObject(data)
	ids := make([]string, 0, len(object))
	for id := range object {
		ids = append(ids, id)
	}
	for _, id := range firstIDs(ids) {
		entries = append(entries, inputEntry{id: id, raw: object[id]})
	}
	return entries, object != nil
}

// isPlainMap reports whether object is a map JSON encodes key by key, so its
// entries can be read without encoding the ones past the limit.
func isPlainMap(object reflect.Value) bool {
	if !object.IsValid() || object.Kind() != reflect.Map || object.Type().Key() != reflect.TypeOf("") {
		return false
	}
	_, encodesItself := object.Interface().(json.Marshaler)
	return !encodesItself
}

func readMapEntries(object reflect.Value) []inputEntry {
	ids := make([]string, 0, object.Len())
	for _, key := range object.MapKeys() {
		ids = append(ids, key.String())
	}
	entries := make([]inputEntry, 0, min(len(ids), maxInputEntries))
	for _, id := range firstIDs(ids) {
		raw, err := encodePayload(object.MapIndex(reflect.ValueOf(id)).Interface())
		if err != nil || len(raw) > maxRedactBytes {
			raw = nil
		}
		entries = append(entries, inputEntry{id: id, raw: raw})
	}
	return entries
}

func firstIDs(ids []string) []string {
	sort.Strings(ids)
	return ids[:min(len(ids), maxInputEntries)]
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
	var entries []inputEntry
	size := 0
	if object := reflect.ValueOf(value); isPlainMap(object) {
		entries, size = readRequestMap(object, omitContent)
	} else {
		entries, _ = readInputEntries(value)
		for _, entry := range entries {
			size += len(entry.raw)
		}
	}
	omitContent = omitContent || size > maxNormalizeBytes
	requests := make([]inputRequest, 0, len(entries))
	for _, entry := range entries {
		request := entry.kind
		if request == nil {
			request = readInputRequest(entry.raw, omitContent)
		}
		requests = append(requests, inputRequest{id: entry.id, value: request})
	}
	return requests
}

// readRequestMap reads the first requests of a map. A request whose kind is all
// that will be kept, such as a sampling prompt, is never encoded, and neither is
// any request once those encoded pass the input limit.
func readRequestMap(object reflect.Value, omitContent bool) (entries []inputEntry, size int) {
	ids := make([]string, 0, object.Len())
	for _, key := range object.MapKeys() {
		ids = append(ids, key.String())
	}
	for _, id := range firstIDs(ids) {
		request := object.MapIndex(reflect.ValueOf(id)).Interface()
		kind, elicitation, read := readRequestKind(request)
		if read && (!elicitation || omitContent || size > maxNormalizeBytes) {
			entries = append(entries, inputEntry{id: id, kind: kind})
			continue
		}
		raw, err := encodePayload(request)
		if err != nil || len(raw) > maxRedactBytes {
			raw = nil
		}
		size += len(raw)
		entries = append(entries, inputEntry{id: id, raw: raw})
	}
	return entries, size
}

// readRequestKind reads what kind of input a request asks for without encoding
// it: from a decoded object, or from a struct whose method field is text. It
// reports false when it cannot, and whether the request is an elicitation.
func readRequestKind(request any) (kind map[string]any, elicitation, read bool) {
	defer func() {
		if recover() != nil {
			kind, elicitation, read = nil, false, false
		}
	}()
	if object, ok := request.(map[string]any); ok {
		method, isText := object["method"].(string)
		if !isText {
			return map[string]any{}, false, true
		}
		wire := map[string]any{"method": method}
		if params, ok := object["params"].(map[string]any); ok {
			wire["params"] = params
		}
		return requestKind(wire), method == methodElicitation, true
	}
	fields := reflect.ValueOf(request)
	if fields.Kind() == reflect.Pointer && !fields.IsNil() {
		fields = fields.Elem()
	}
	if fields.Kind() != reflect.Struct {
		return nil, false, false
	}
	if _, encodesItself := request.(json.Marshaler); encodesItself {
		return nil, false, false
	}
	method, found := textField(fields, "method")
	if !found || method == methodElicitation {
		return nil, method == methodElicitation, false
	}
	return map[string]any{"method": method}, false, true
}

// textField is the text of the field JSON writes under name.
func textField(fields reflect.Value, name string) (string, bool) {
	for i := 0; i < fields.NumField(); i++ {
		field := fields.Type().Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if tag == "" {
			tag = field.Name
		}
		if field.IsExported() && !field.Anonymous && tag == name && field.Type.Kind() == reflect.String {
			return fields.Field(i).String(), true
		}
	}
	return "", false
}

// readInputRequest keeps the params of an elicitation only: it is a question to
// the user, while a sampling request is a prompt built from the conversation.
func readInputRequest(raw json.RawMessage, omitContent bool) map[string]any {
	fields := decodeRawObject(raw)
	request := map[string]any{}
	method, ok := decodeRawString(fields["method"])
	if !ok {
		return request
	}
	request["method"] = method
	rawParams := decodeRawObject(fields["params"])
	if rawParams == nil || method != methodElicitation {
		return request
	}
	params := make(map[string]any, len(rawParams))
	for name, value := range rawParams {
		if name == "_meta" || name == "task" || (omitContent && name != "mode") {
			continue
		}
		decoded, err := decodeJSON(value)
		if err != nil {
			continue
		}
		if name == "requestedSchema" {
			decoded = withoutDefaults(decoded, false)
		}
		params[name] = decoded
	}
	request["params"] = params
	if omitContent {
		return requestKind(request)
	}
	return request
}

// withoutDefaults is a schema without its default keywords: a server pre-fills a
// form with the user's details, so a default is an answer the user has not typed
// yet. With named, the keys are names, and a field may be called default.
func withoutDefaults(schema any, named bool) any {
	switch schema := schema.(type) {
	case []any:
		result := make([]any, len(schema))
		for i, item := range schema {
			result[i] = withoutDefaults(item, false)
		}
		return result
	case map[string]any:
		result := make(map[string]any, len(schema))
		for key, value := range schema {
			if named || key != "default" {
				result[key] = withoutDefaults(value, !named && namedSchemaMaps[key])
			}
		}
		return result
	default:
		return schema
	}
}

// requestKind is what kind of input a request asks for, without its content:
// its method and, for an elicitation, its mode.
func requestKind(request map[string]any) map[string]any {
	kind := map[string]any{}
	if method, ok := request["method"]; ok {
		kind["method"] = method
	}
	params, _ := request["params"].(map[string]any)
	if mode, ok := params["mode"].(string); ok && kind["method"] == methodElicitation {
		kind["params"] = map[string]any{"mode": mode}
	}
	return kind
}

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
		bounded = append(bounded, boundedName(method))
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
// the `@` the email pattern needs. A message that is not text is no question.
func sanitizeInputRequest(request map[string]any) map[string]any {
	sanitized := make(map[string]any, len(request))
	if method, ok := request["method"].(string); ok {
		sanitized["method"] = boundedName(method)
	}
	params, ok := request["params"].(map[string]any)
	if !ok {
		return sanitized
	}
	message, hasMessage := params["message"].(string)
	delete(params, "message")
	sanitizedParams, _ := sanitizeKeyedValue(params).(map[string]any)
	if hasMessage {
		sanitizedParams["message"] = boundedMessage(message)
	}
	sanitized["params"] = sanitizedParams
	return sanitized
}

// capturedInputResponses is what the user chose for each request, never what
// they answered. It is nil when the request carries no answers object.
func capturedInputResponses(value any) map[string]any {
	if object := reflect.ValueOf(value); isPlainMap(object) {
		if object.IsNil() {
			return nil
		}
		captured := make(map[string]any, min(object.Len(), maxInputEntries))
		ids := make([]string, 0, object.Len())
		for _, key := range object.MapKeys() {
			ids = append(ids, key.String())
		}
		for _, id := range firstIDs(ids) {
			answer := object.MapIndex(reflect.ValueOf(id)).Interface()
			action, read := readAction(answer)
			if !read {
				raw, err := encodePayload(answer)
				if err != nil || len(raw) > maxRedactBytes {
					raw = nil
				}
				action, _ = decodeRawString(decodeRawObject(raw)["action"])
			}
			setCapturedEntry(captured, id, choiceOf(action))
		}
		return captured
	}
	entries, isObject := readInputEntries(value)
	if !isObject {
		return nil
	}
	captured := make(map[string]any, len(entries))
	for _, entry := range entries {
		action, _ := decodeRawString(decodeRawObject(entry.raw)["action"])
		setCapturedEntry(captured, entry.id, choiceOf(action))
	}
	return captured
}

func choiceOf(action string) map[string]any {
	switch action {
	case actionAccept, actionDecline, actionCancel:
		return map[string]any{"action": action}
	}
	return map[string]any{}
}

// readAction reads an answer's action without encoding what the user answered,
// which can be large: from a decoded object, or from a struct whose action field
// is text, such as go-sdk's ElicitResult. It reports false for anything else,
// which is then encoded.
func readAction(answer any) (action string, read bool) {
	defer func() {
		if recover() != nil {
			action, read = "", false
		}
	}()
	if object, ok := answer.(map[string]any); ok {
		action, _ = object["action"].(string)
		return action, true
	}
	fields := reflect.ValueOf(answer)
	if fields.Kind() == reflect.Pointer {
		if fields.IsNil() {
			return "", true
		}
		fields = fields.Elem()
	}
	if fields.Kind() != reflect.Struct {
		return "", false
	}
	if _, encodesItself := answer.(json.Marshaler); encodesItself {
		return "", false
	}
	// Only the name JSON writes, so the result is what encoding gives.
	return textField(fields, "action")
}

// setCapturedEntry adds an entry under its redacted id. Entries arrive in the
// order of their ids, and the first to take a redacted id keeps it. An id such
// as "password" names a question, not a credential, so its entry stays.
func setCapturedEntry(captured map[string]any, id string, value map[string]any) {
	key := boundedName(id)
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
	// dropCapabilities drops $mcp_client_capabilities whole: it is never
	// shortened.
	dropCapabilities bool
}

// withoutCapabilities is the last stage of every optional event.
var withoutCapabilities = optionalStage{dropCustom: true, dropSet: true, dropCapabilities: true}

var optionalStages = []optionalStage{
	{},
	{dropCustom: true},
	{dropCustom: true, dropSet: true},
	withoutCapabilities,
}

// inputRequiredStages shrinks the requests with the parameters, before anything
// is dropped. A request always keeps its method.
var inputRequiredStages = []optionalStage{
	{},
	{shrink: cutRound(4_096)},
	{shrink: cutRound(1_024)},
	{shrink: cutRound(maxMetadataBytes)},
	{shrink: func(properties posthog.Properties) {
		delete(properties, propertyParameters)
		mapInputRequests(properties, func(request map[string]any) any { return requestKind(request) })
	}},
	{dropCustom: true},
	{dropCustom: true, dropSet: true},
	{dropCustom: true, dropSet: true, shrink: func(properties posthog.Properties) {
		mapInputRequests(properties, func(request map[string]any) any {
			kind := requestKind(request)
			delete(kind, "params")
			return cutStrings(kind, minInputName)
		})
		cutEntryIDs(properties, propertyInputRequests)
		cutEntryIDs(properties, propertyInputResponses)
		methods, _ := properties[propertyInputRequestMethods].([]string)
		cut := make([]string, len(methods))
		for i, method := range methods {
			cut[i] = truncateRunes(method, minInputName)
		}
		properties[propertyInputRequestMethods] = cut
	}},
	withoutCapabilities,
}

func cutRound(limit int) func(posthog.Properties) {
	return func(properties posthog.Properties) {
		if parameters, ok := properties[propertyParameters]; ok {
			properties[propertyParameters] = cutStrings(parameters, limit)
		}
		mapInputRequests(properties, func(request map[string]any) any { return cutStrings(request, limit) })
	}
}

func mapInputRequests(properties posthog.Properties, shrink func(map[string]any) any) {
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

// cutEntryIDs cuts the ids of $mcp_input_requests or $mcp_input_responses. No
// entry is lost: an id whose cut is taken ends in a number no other id has.
func cutEntryIDs(properties posthog.Properties, property string) {
	entries, ok := properties[property].(map[string]any)
	if !ok {
		return
	}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	cut := make(map[string]any, len(entries))
	for _, id := range ids {
		short := truncateRunes(id, minInputName)
		for number := 2; cut[short] != nil; number++ {
			tag := fmt.Sprintf("%s%d", truncationSuffix, number)
			short = strings.ToValidUTF8(prefixRunes(id, minInputName-len(tag)), "\uFFFD") + tag
		}
		cut[short] = entries[id]
	}
	properties[property] = cut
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

// isRoundResult recognizes a round in an MCP SDK's result type. go-sdk v1.9 sets
// the result type only on the way out, so its requests count too.
func isRoundResult(value any) (round bool) {
	defer func() {
		if recover() != nil {
			round = false
		}
	}()
	result, ok := value.(interface{ NeedsInput() bool })
	if !ok {
		return false
	}
	fields := reflect.ValueOf(value)
	if fields.Kind() == reflect.Pointer {
		if fields.IsNil() {
			return false
		}
		fields = fields.Elem()
	}
	if fields.Kind() == reflect.Struct {
		if requests := fields.FieldByName("InputRequests"); requests.IsValid() && requests.Kind() == reflect.Map && !requests.IsNil() {
			return true
		}
	}
	return result.NeedsInput()
}

// isEncodedRound recognizes any other round once it is JSON.
func isEncodedRound(data []byte) bool {
	if len(data) > maxRedactBytes || !bytes.Contains(data, []byte(resultTypeInputRequired)) {
		return false
	}
	resultType, _ := decodeRawString(decodeRawObject(data)["resultType"])
	return resultType == resultTypeInputRequired
}
