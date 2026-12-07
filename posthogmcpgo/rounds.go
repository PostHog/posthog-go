package posthogmcpgo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/posthog/posthog-go/v2/posthogmcp"
)

// errorTypeInputRequired is the $mcp_error_type of a call whose input_required
// rounds ended without a final outcome.
const errorTypeInputRequired = "input_required"

// firstRoundRevision is the first protocol revision whose clients receive
// input_required rounds. Revisions are dates, so they compare as text.
const firstRoundRevision = "2026-07-28"

// The input_required API exists from mcp-go v1, and the adapter builds against
// v0.58.0, so it is reached by name.

// asksForInput reports whether result is an input_required round.
func asksForInput(result *mcp.CallToolResult) bool {
	round, ok := any(result).(interface{ NeedsInput() bool })
	return ok && result != nil && round.NeedsInput()
}

// receivesRounds reports whether the client of a request gets rounds itself,
// by mcp-go's own rule. For any other client mcp-go gets the input and runs the
// handler again, so a round it returns is not one the client receives.
func receivesRounds(ctx context.Context, req mcp.CallToolRequest) bool {
	var version string
	if meta, ok := any(req.Params.Meta).(interface{ ProtocolVersion() string }); ok && req.Params.Meta != nil {
		version = meta.ProtocolVersion()
	}
	if version == "" {
		if session, ok := server.ClientSessionFromContext(ctx).(interface{ ProtocolVersion() string }); ok {
			version = session.ProtocolVersion()
		}
	}
	return isRoundRevision(version)
}

// isRoundRevision is mcp-go's own test: a valid date, from the first revision
// with rounds. Anything else gets mcp-go's legacy handling.
func isRoundRevision(version string) bool {
	_, err := time.Parse(time.DateOnly, version)
	return err == nil && len(version) == len(time.DateOnly) && version >= firstRoundRevision
}

// inputResponses are the answers a client's retry carries to the round before
// it, or nil. mcp-go also sets them when it runs a handler again for a legacy
// client, which sent none.
func inputResponses(ctx context.Context, req mcp.CallToolRequest) any {
	responses := reflect.ValueOf(req.Params).FieldByName("InputResponses")
	if !responses.IsValid() || responses.IsZero() || !receivesRounds(ctx, req) {
		return nil
	}
	return responses.Interface()
}

// capturedResponse is what $mcp_response records of result: never the
// requestState.
func capturedResponse(result *mcp.CallToolResult) any {
	copied := *result
	for _, name := range []string{"InputRequests", "RequestState"} {
		if field := reflect.ValueOf(&copied).Elem().FieldByName(name); field.IsValid() {
			field.SetZero()
		}
	}
	return &copied
}

// captureInputRequired captures a round from the call it would have been.
func (in *instrumentation) captureInputRequired(
	ctx context.Context,
	result *mcp.CallToolResult,
	call posthogmcp.ToolCall,
) error {
	requests := reflect.ValueOf(result).Elem().FieldByName("InputRequests")
	if !requests.IsValid() {
		return errors.New("input requests: the result has no InputRequests")
	}
	encoded, err := json.Marshal(requests.Interface())
	if err != nil {
		return fmt.Errorf("input requests: %w", err)
	}
	round := posthogmcp.InputRequired{
		EventContext: posthogmcp.EventContext{
			DistinctID:      call.DistinctID,
			SessionID:       call.SessionID,
			SessionSource:   call.SessionSource,
			Groups:          call.Groups,
			SetProperties:   call.SetProperties,
			ServerName:      call.ServerName,
			ServerVersion:   call.ServerVersion,
			ClientName:      call.ClientName,
			ClientVersion:   call.ClientVersion,
			ProtocolVersion: call.ProtocolVersion,
			ClientUserAgent: call.ClientUserAgent,
			VendorClient:    call.VendorClient,
			Properties:      call.Properties,
			EventOptions:    call.EventOptions,
			Timestamp:       call.Timestamp,
		},
		ToolName:           call.ToolName,
		Duration:           call.Duration,
		InputRequests:      json.RawMessage(encoded),
		OmitRequestContent: !in.captureResponses,
		InputResponses:     call.InputResponses,
		Parameters:         call.Parameters,
	}
	return capture(ctx, func(ctx context.Context) error { return in.analytics.CaptureInputRequired(ctx, round) })
}
