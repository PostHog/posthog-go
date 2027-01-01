package posthogmcp

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
)

type preparedToolCall struct {
	call                  ToolCall
	distinctID            string
	explicitID            bool
	sessionID             string
	sessionSource         SessionSource
	conversationID        string
	clientUserAgent       string
	vendorClient          string
	toolName              string
	intent                string
	intentSource          IntentSource
	model                 string
	modelSource           ModelSource
	errorType             string
	exceptionType         string
	errorMessage          string
	propertyProfileOptOut bool
	parameters            any
	response              any
	responseBytes         int
	inputResponses        map[string]any
	clientCapabilities    []string
	round                 bool
	groups                posthog.Groups
	setProperties         posthog.Properties
	custom                posthog.Properties
}

func (p preparedToolCall) messages(cfg config) ([]namedMessage, error) {
	capture, err := p.buildCapture()
	if err != nil {
		return nil, err
	}
	messages := []namedMessage{{name: eventToolCall, message: capture}}

	if p.call.Error != nil && cfg.exceptionAutocapture {
		exception, err := p.buildException()
		if err != nil {
			return nil, err
		}
		messages = append(messages, namedMessage{name: "$exception", message: exception})
	}
	return messages, nil
}

// emptyJSONObject is what a client sends for an empty context, which is no intent.
const emptyJSONObject = "{}"

func prepareToolCall(call ToolCall, captureErrorMessages bool) (preparedToolCall, error) {
	if strings.TrimSpace(call.ToolName) == "" {
		return preparedToolCall{}, errors.New("posthogmcp: ToolName must not be blank")
	}
	if call.Duration < 0 {
		return preparedToolCall{}, errors.New("posthogmcp: Duration must not be negative")
	}
	if call.IntentSource != "" &&
		call.IntentSource != IntentSourceContextParameter &&
		call.IntentSource != IntentSourceInferred {
		return preparedToolCall{}, errors.New("posthogmcp: invalid IntentSource")
	}

	call.IsError = call.IsError || call.Error != nil
	explicitID := call.DistinctID != ""
	prepared := preparedToolCall{
		call:                  call,
		explicitID:            explicitID,
		propertyProfileOptOut: personProfileOptOut(call.Properties),
		toolName:              truncateUTF8(sanitizeResourceName(call.ToolName), maxResourceNameBytes),
	}
	if !call.SessionSource.valid() {
		return preparedToolCall{}, errors.New("posthogmcp: invalid SessionSource")
	}
	prepared.sessionID, prepared.sessionSource, prepared.conversationID = resolveSession(call)
	switch {
	case call.DistinctID != "":
		prepared.distinctID = call.DistinctID
	case prepared.sessionID != "":
		prepared.distinctID = prepared.sessionID
	default:
		prepared.distinctID = "anonymous"
	}

	intent := strings.TrimSpace(call.Intent)
	if intent != "" && intent != emptyJSONObject {
		prepared.intent = boundedFreeText(intent, maxIntentBytes)
		prepared.intentSource = call.IntentSource
		if prepared.intentSource == "" {
			prepared.intentSource = IntentSourceContextParameter
		}
	}

	prepared.clientCapabilities = clientCapabilityTokens(call.RequestMeta)
	prepared.clientUserAgent = boundedClientHeader(call.ClientUserAgent)
	prepared.vendorClient = boundedClientHeader(call.VendorClient)
	prepared.model = normalizeModel(call.LLMModel)
	if prepared.model != "" {
		prepared.modelSource = call.LLMModelSource
		if prepared.modelSource != "" &&
			prepared.modelSource != ModelSourceClientMetadata &&
			prepared.modelSource != ModelSourceSelfReported {
			return preparedToolCall{}, errors.New("posthogmcp: invalid LLMModelSource")
		}
		if prepared.modelSource == "" {
			prepared.modelSource = ModelSourceSelfReported
		}
	}

	var err error
	prepared.parameters, err = prepareParameters(call.Parameters)
	if err != nil {
		return preparedToolCall{}, err
	}
	prepared.response, prepared.responseBytes, prepared.round, err = prepareResponse(call.Response, call.OmitResponse)
	if err != nil {
		return preparedToolCall{}, err
	}
	prepared.inputResponses = capturedInputResponses(call.InputResponses)
	prepared.groups, err = prepareGroups(call.Groups)
	if err != nil {
		return preparedToolCall{}, err
	}
	prepared.setProperties, err = prepareProperties("SetProperties", call.SetProperties)
	if err != nil {
		return preparedToolCall{}, err
	}
	custom := make(posthog.Properties, len(call.Properties))
	for key, value := range call.Properties {
		if isReservedCustomProperty(key) {
			continue
		}
		custom[key] = value
	}
	prepared.custom, err = prepareProperties("Properties", custom)
	if err != nil {
		return preparedToolCall{}, err
	}

	if call.IsError {
		prepared.exceptionType = errorTypeName(call.Error)
		if prepared.exceptionType == "" {
			prepared.exceptionType = defaultErrorType
		}
		prepared.exceptionType = truncateUTF8(prepared.exceptionType, maxMetadataBytes)
		prepared.errorType = truncateUTF8(strings.TrimSpace(call.ErrorType), maxMetadataBytes)
		if prepared.errorType == "" {
			prepared.errorType = prepared.exceptionType
		}

		prepared.errorMessage = fmt.Sprintf("Tool %s returned an error", prepared.toolName)
		if call.Error != nil && captureErrorMessages {
			provided, err := safeErrorMessage(call.Error)
			if err != nil {
				return preparedToolCall{}, err
			}
			if strings.TrimSpace(provided) != "" {
				prepared.errorMessage = truncateUTF8(sanitizeString(provided), maxErrorMessageBytes)
			}
		}
	}

	return prepared, nil
}

func isReservedCustomProperty(key string) bool {
	if strings.HasPrefix(key, "$mcp_") {
		return true
	}
	switch key {
	case propertyGroups,
		propertySet,
		propertyProcessProfile,
		propertySessionID,
		propertyExceptionLevel,
		propertyExceptionSource,
		"$debug_images",
		"$exception_fingerprint",
		"$exception_fingerprint_record",
		"$exception_fingerprint_version",
		"$exception_functions",
		"$exception_handled",
		"$exception_issue_id",
		"$exception_list",
		"$exception_release",
		"$exception_sources",
		"$exception_types",
		"$exception_values",
		"$cymbal_errors":
		return true
	default:
		return false
	}
}

func normalizeModel(model string) string {
	model = strings.TrimSpace(model)
	if strings.EqualFold(model, "unknown") {
		return ""
	}
	return boundedMetadata(model)
}

func boundedMetadata(value string) string {
	return truncateUTF8(sanitizeString(value), maxMetadataBytes)
}

// boundedClientHeader redacts known credential shapes without the entropy
// detector, which reads version tokens such as AppleWebKit/537.36 as secrets
// and would erase the headers that identify the calling client.
func boundedClientHeader(value string) string {
	return truncateUTF8(sanitizeResourceName(value), maxMetadataBytes)
}

func prepareParameters(value any) (any, error) {
	normalized, err := normalizePayload("Parameters", value)
	if err != nil {
		return nil, err
	}
	return truncateValue(sanitizeCapturedValue(normalized)), nil
}

// prepareResponse returns what is captured of value and its size, 0 when it has
// none. With omit it keeps only the size, rounded up. It also reports whether
// value is an input_required round, which is no response, so nothing of it is kept.
func prepareResponse(value any, omit bool) (response any, size int, round bool, err error) {
	if value == nil {
		return nil, 0, false, nil
	}
	if isRoundResult(value) {
		return nil, 0, true, nil
	}
	result := readToolResult(value)
	if result.isRound() {
		return nil, 0, true, nil
	}
	size = result.size()
	if omit {
		return nil, roundedUp(size), false, nil
	}
	response, round, err = captureResponse(value)
	if round {
		size = 0
	}
	return response, size, round, err
}

// captureResponse is prepareResponse for a response that is captured.
func captureResponse(value any) (response any, round bool, err error) {
	data, err := encodePayload(redactMediaBeforeNormalize(value))
	if err != nil {
		return nil, false, packageError("normalize Response", err)
	}
	if isEncodedRound(data) {
		return nil, true, nil
	}
	normalized, err := normalizeEncoded("Response", data)
	if err != nil {
		return nil, false, err
	}
	if result, ok := normalized.(map[string]any); ok {
		// Decoded, so an escaped spelling of the type is caught too.
		if result["resultType"] == resultTypeInputRequired {
			return nil, true, nil
		}
		// Server state the client echoes back, never part of what the tool returned.
		delete(result, "requestState")
	}
	return truncateValue(sanitizeResponse(normalized)), false, nil
}

func prepareProperties(field string, properties posthog.Properties) (posthog.Properties, error) {
	if len(properties) == 0 {
		return nil, nil
	}
	normalized, err := normalizePayload(field, properties)
	if err != nil {
		return nil, err
	}
	value, ok := truncateValue(sanitizeMetadataValue(normalized)).(map[string]any)
	if !ok {
		return nil, errors.New("posthogmcp: normalized properties must be an object")
	}
	return posthog.Properties(value), nil
}

func prepareGroups(groups posthog.Groups) (posthog.Groups, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	normalized, err := normalizePayload("Groups", groups)
	if err != nil {
		return nil, err
	}
	value, ok := truncateValue(sanitizeMetadataValue(normalized)).(map[string]any)
	if !ok {
		return nil, errors.New("posthogmcp: normalized groups must be an object")
	}
	prepared := make(posthog.Groups, len(value))
	for groupType, groupKey := range value {
		key, ok := groupKey.(string)
		if !ok {
			return nil, errors.New("posthogmcp: normalized group keys must be strings")
		}
		prepared[groupType] = key
	}
	return prepared, nil
}

func safeErrorMessage(err error) (message string, resultErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			message = ""
			resultErr = errors.New("posthogmcp: Error method panicked")
		}
	}()
	return err.Error(), nil
}

func personProfileOptOut(properties posthog.Properties) bool {
	value, ok := properties[propertyProcessProfile]
	if !ok {
		return false
	}
	disabled, ok := value.(bool)
	return ok && !disabled
}

func (p preparedToolCall) baseProperties() posthog.Properties {
	properties := posthog.NewProperties().
		Set(propertySource, analyticsSource).
		Set(propertyResourceName, p.toolName).
		Set(propertyToolName, p.toolName).
		Set(propertyDurationMS, float64(p.call.Duration)/float64(time.Millisecond)).
		Set(propertyIsError, p.call.IsError)

	setStringProperty(properties, propertyToolDescription, truncateUTF8(p.call.ToolDescription, maxStringBytes))
	setStringProperty(properties, propertyToolCategory, truncateUTF8(p.call.ToolCategory, maxMetadataBytes))
	p.setIdentityProperties(properties)
	p.setModelAndIntentProperties(properties)
	if p.parameters != nil {
		properties[propertyParameters] = p.parameters
	}
	if p.response != nil {
		properties[propertyResponse] = p.response
	}
	if p.responseBytes > 0 {
		properties[propertyResponseBytes] = p.responseBytes
	}
	p.setInputResponses(properties)
	if p.call.IsError {
		properties[propertyErrorType] = p.errorType
		properties[propertyErrorMessage] = p.errorMessage
	}
	return properties
}

func (p preparedToolCall) setInputResponses(properties posthog.Properties) {
	if p.inputResponses != nil {
		properties[propertyInputResponses] = p.inputResponses
	}
}

func (p preparedToolCall) setModelAndIntentProperties(properties posthog.Properties) {
	setStringProperty(properties, propertyLLMModel, p.model)
	if p.model != "" {
		properties[propertyLLMModelSource] = string(p.modelSource)
	}
	setStringProperty(properties, propertyIntent, p.intent)
	if p.intent != "" {
		properties[propertyIntentSource] = string(p.intentSource)
	}
}

// setIdentityProperties sets the session, conversation, client and server
// identity every MCP event carries.
func (p preparedToolCall) setIdentityProperties(properties posthog.Properties) {
	p.setSessionProperties(properties)
	setStringProperty(properties, propertyClientUserAgent, p.clientUserAgent)
	setStringProperty(properties, propertyVendorClient, p.vendorClient)
	setStringProperty(properties, propertyServerName, truncateUTF8(p.call.ServerName, maxMetadataBytes))
	setStringProperty(properties, propertyServerVersion, truncateUTF8(p.call.ServerVersion, maxMetadataBytes))
	setStringProperty(properties, propertyClientName, truncateUTF8(p.call.ClientName, maxMetadataBytes))
	setStringProperty(properties, propertyClientVersion, truncateUTF8(p.call.ClientVersion, maxMetadataBytes))
	setStringProperty(properties, propertyProtocolVersion, truncateUTF8(p.call.ProtocolVersion, maxMetadataBytes))
	// Nil is a request that declared no capabilities this way, so no property;
	// empty is one that declared none, sent as [].
	if p.clientCapabilities != nil {
		properties[propertyClientCapabilities] = p.clientCapabilities
	}
}

func (p preparedToolCall) setSessionProperties(properties posthog.Properties) {
	setStringProperty(properties, propertySessionID, p.sessionID)
	setStringProperty(properties, propertySessionSource, string(p.sessionSource))
	setStringProperty(properties, propertyConversationID, p.conversationID)
}

func setStringProperty(properties posthog.Properties, key, value string) {
	if value != "" {
		properties[key] = value
	}
}

func applyIdentityProperties(properties posthog.Properties, p preparedToolCall, includeSet bool) {
	applyLibrary(properties)
	if len(p.groups) > 0 {
		properties[propertyGroups] = p.groups
	}
	if p.explicitID {
		if includeSet && len(p.setProperties) > 0 {
			properties[propertySet] = p.setProperties
		}
	}
}

// applyLibrary labels the event with this package's $lib and $lib_version when
// the caller's properties set no $lib, replacing a lone $lib_version. A set
// $lib is a non-empty string, as in the core SDK. A caller's $lib wins with its
// own $lib_version, and gets this package's version only when it names this
// package and has none.
func applyLibrary(properties posthog.Properties) {
	lib, _ := properties[propertyLib].(string)
	switch {
	case lib == "":
		properties[propertyLib] = library
		properties[propertyLibVersion] = posthog.Version
	case lib == library:
		if version, _ := properties[propertyLibVersion].(string); version == "" {
			properties[propertyLibVersion] = posthog.Version
		}
	}
}

// options returns the event's capture options: the caller's EventOptions plus
// the person profile opt-out. The opt-out goes in as an option, not a
// property, so it wins over client and request-context defaults.
func (p preparedToolCall) options() posthog.Options {
	options := make(posthog.Options, len(p.call.EventOptions)+1)
	for name, value := range p.call.EventOptions {
		options[name] = value
	}
	switch {
	case !p.explicitID:
		// The fallback distinct ID is a session or "anonymous", so a person
		// profile would be wrong whatever the caller asked for.
		options[optionProcessProfile] = false
	case p.propertyProfileOptOut && isNilOption(options[optionProcessProfile]):
		options[optionProcessProfile] = false
	}
	if len(options) == 0 {
		return nil
	}
	return options
}

// isNilOption reports whether an option value counts as unset: nil, or a nil
// pointer, map, slice or interface, as in the core SDK.
func isNilOption(v interface{}) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface:
		return rv.IsNil()
	}
	return false
}

// customOrLibrary returns the caller's custom properties, or only their $lib
// and $lib_version when the event drops custom properties to fit, so a
// smaller event keeps the caller's label. Only string values are kept: the
// size bound can truncate a string but not a non-string value.
func (p preparedToolCall) customOrLibrary(includeCustom bool) posthog.Properties {
	if includeCustom {
		return p.custom
	}
	var lib posthog.Properties
	for _, key := range []string{propertyLib, propertyLibVersion} {
		value, ok := p.custom[key]
		if !ok {
			continue
		}
		if _, isString := value.(string); !isString {
			continue
		}
		if lib == nil {
			lib = posthog.Properties{}
		}
		lib[key] = value
	}
	return lib
}

func mergeProperties(base, custom posthog.Properties) posthog.Properties {
	// Sized by base alone: a sum of lengths is an allocation size CodeQL cannot bound.
	result := make(posthog.Properties, len(base))
	for key, value := range base {
		result[key] = value
	}
	for key, value := range custom {
		result[key] = value
	}
	return result
}

func messageSize(message posthog.Message) (int, error) {
	data, err := marshalJSONSafely(message.APIfy())
	if err != nil {
		return 0, packageError("measure event", err)
	}
	return len(data), nil
}
