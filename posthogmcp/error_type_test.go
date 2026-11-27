package posthogmcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/posthog/posthog-go/v2/posthogmcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorTypes pins each constant to the wire value PostHog groups failures by.
var errorTypes = map[string]string{
	posthogmcp.ErrorTypeValidation:     "validation",
	posthogmcp.ErrorTypePermission:     "permission",
	posthogmcp.ErrorTypeMissingContext: "missing_context",
	posthogmcp.ErrorTypeNotFound:       "not_found",
	posthogmcp.ErrorTypeTimeout:        "timeout",
	posthogmcp.ErrorTypeRateLimited:    "rate_limited",
	posthogmcp.ErrorTypeAPI4xx:         "api_4xx",
	posthogmcp.ErrorTypeAPI5xx:         "api_5xx",
	posthogmcp.ErrorTypeCancelled:      "cancelled",
	posthogmcp.ErrorTypeInputRequired:  "input_required",
	posthogmcp.ErrorTypeInternal:       "internal",
}

func TestErrorTypeConstantValues(t *testing.T) {
	// A map literal with duplicate constant keys does not compile, so the
	// length also proves the constants are distinct.
	require.Len(t, errorTypes, 11)
	for constant, want := range errorTypes {
		assert.Equal(t, want, constant)
	}
}

func TestErrorTypeConstantsReachTheCaptureRequest(t *testing.T) {
	bodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read capture request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		bodies <- body
		var request struct {
			Batch []struct {
				UUID string `json:"uuid"`
			} `json:"batch"`
		}
		results := map[string]any{}
		if json.Unmarshal(body, &request) == nil {
			for _, event := range request.Batch {
				results[event.UUID] = map[string]string{"result": "ok"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()

	client, err := posthog.NewWithConfig("test-key", posthog.Config{Endpoint: server.URL, BatchSize: 1})
	require.NoError(t, err)
	defer client.Close()
	analytics := posthogmcp.New(client, posthogmcp.WithExceptionAutocapture(false))

	for errorType := range errorTypes {
		t.Run(errorType, func(t *testing.T) {
			require.NoError(t, analytics.CaptureToolCall(context.Background(), posthogmcp.ToolCall{
				ToolName:   "query",
				DistinctID: "user_1",
				Error:      errors.New("query failed"),
				ErrorType:  errorType,
			}))
			select {
			case body := <-bodies:
				var payload struct {
					Batch []struct {
						Event      string         `json:"event"`
						Properties map[string]any `json:"properties"`
					} `json:"batch"`
				}
				require.NoError(t, json.Unmarshal(body, &payload))
				require.Len(t, payload.Batch, 1)
				event := payload.Batch[0]
				assert.Equal(t, "$mcp_tool_call", event.Event)
				assert.Equal(t, true, event.Properties["$mcp_is_error"])
				assert.Equal(t, errorType, event.Properties["$mcp_error_type"])
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for capture request")
			}
		})
	}
}
