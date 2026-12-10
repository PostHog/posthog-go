package posthogmcp

import (
	"reflect"
	"strings"
)

// Explicit values for ToolCall.ErrorType. They are the shared vocabulary of
// failure categories that PostHog's MCP Analytics groups failed tool calls by,
// so failures group the same way across servers and languages. The list is the
// "Failure capture" requirement of the mcp-analytics sdk-spec:
// https://github.com/PostHog/sdk-specs/blob/main/openspec/specs/mcp-analytics/spec.md#requirement-failure-capture
const (
	// ErrorTypeValidation is for arguments the agent must fix.
	ErrorTypeValidation = "validation"
	// ErrorTypePermission is for a caller that is not allowed to do the call.
	ErrorTypePermission = "permission"
	// ErrorTypeMissingContext is for a call that lacks context it needs, such
	// as a selected project or organization.
	ErrorTypeMissingContext = "missing_context"
	// ErrorTypeNotFound is for a resource the call names that does not exist.
	ErrorTypeNotFound = "not_found"
	// ErrorTypeTimeout is for a call that ran out of time.
	ErrorTypeTimeout = "timeout"
	// ErrorTypeRateLimited is for a call refused by a rate limit.
	ErrorTypeRateLimited = "rate_limited"
	// ErrorTypeAPI4xx is for an upstream API that answered with a 4xx status.
	ErrorTypeAPI4xx = "api_4xx"
	// ErrorTypeAPI5xx is for an upstream API that answered with a 5xx status.
	ErrorTypeAPI5xx = "api_5xx"
	// ErrorTypeCancelled is for a call that was cancelled before it finished.
	ErrorTypeCancelled = "cancelled"
	// ErrorTypeInputRequired is for a call that ended waiting for input from
	// the client.
	ErrorTypeInputRequired = "input_required"
	// ErrorTypeInternal is for a fault in the server itself.
	ErrorTypeInternal = "internal"
)

const defaultErrorType = "Error"

// wrapperErrorTypes only carry a message or wrap other errors, so they say
// nothing about what failed: the standard library's and github.com/pkg/errors'.
var wrapperErrorTypes = map[string]bool{
	"errors.errorString": true,
	"errors.joinError":   true,
	"fmt.wrapError":      true,
	"fmt.wrapErrors":     true,
	"errors.fundamental": true,
	"errors.withStack":   true,
	"errors.withMessage": true,
}

// errorTypeName names err by its Go type, like the exception class Python uses,
// looking past wrapperErrorTypes.
// The name is package-qualified, such as fs.PathError, on purpose:
// posthog.ExceptionItem has no module field. It returns "" when nothing is
// informative.
func errorTypeName(err error) string {
	if err == nil {
		return ""
	}
	name := strings.TrimLeft(reflect.TypeOf(err).String(), "*")
	if !wrapperErrorTypes[name] {
		return name
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() error }:
		return errorTypeName(wrapper.Unwrap())
	case interface{ Cause() error }:
		return errorTypeName(wrapper.Cause())
	case interface{ Unwrap() []error }:
		for _, child := range wrapper.Unwrap() {
			if name := errorTypeName(child); name != "" {
				return name
			}
		}
	}
	return ""
}
