package posthogmcpgo

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
)

func TestInstrumentRecordsTheSizeOfTheToolsOwnResult(t *testing.T) {
	structured := mcp.NewToolResultText(`{"count":3,"note":null}`)
	structured.StructuredContent = map[string]any{"count": 3, "note": nil}
	for _, test := range []struct {
		name        string
		handler     *weatherHandler
		want        any
		wantRounded any
	}{
		{"text", &weatherHandler{result: mcp.NewToolResultText("Found 3 results")}, 54, 1024},
		{"text mcp-go escapes", &weatherHandler{result: mcp.NewToolResultText("<b>&</b>")}, 47, 1024},
		{"structured", &weatherHandler{result: structured}, 110, 1024},
		{"error result", &weatherHandler{result: mcp.NewToolResultError("record not found")}, 55, 1024},
		{"large", &weatherHandler{result: mcp.NewToolResultText(strings.Repeat("a", 2_000_000))}, 2_000_039, 2_000_896},
		{"raised error", &weatherHandler{err: errors.New("upstream timed out")}, nil, nil},
	} {
		for captureResponses, want := range map[bool]any{true: test.want, false: test.wantRounded} {
			t.Run(fmt.Sprintf("%s, capture %t", test.name, captureResponses), func(t *testing.T) {
				queue := &fakeQueue{}
				c := connectInProcess(t, newInstrumentedServer(queue, weatherTool(), test.handler,
					WithCaptureResponses(captureResponses)))

				_, _ = callTool(t, c, "weather", map[string]any{"city": "Melbourne"})

				properties := queue.onlyToolCall(t)
				if want == nil {
					assert.NotContains(t, properties, "$mcp_response_bytes")
				} else {
					assert.EqualValues(t, want, properties["$mcp_response_bytes"])
				}
				if !captureResponses {
					assert.NotContains(t, properties, "$mcp_response")
				}
			})
		}
	}
}
