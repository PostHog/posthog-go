package posthogmcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	posthog "github.com/posthog/posthog-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCaptureToolCallDescriptionAndCategoryCharacterLimits(t *testing.T) {
	// The MCP analytics contract limits both fields to 2,048 characters,
	// including the truncation marker, independently of the event byte budget.
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty"},
		{name: "short", value: "Search documentation", want: "Search documentation"},
		{name: "ASCII at limit", value: strings.Repeat("x", 2048), want: strings.Repeat("x", 2048)},
		{name: "ASCII over limit", value: strings.Repeat("x", 2049), want: strings.Repeat("x", 2045) + "..."},
		{name: "CJK at limit", value: strings.Repeat("文", 2048), want: strings.Repeat("文", 2048)},
		{name: "emoji over limit", value: strings.Repeat("🙂", 2049), want: strings.Repeat("🙂", 2045) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, failed := range []bool{false, true} {
				name := "success"
				if failed {
					name = "failure"
				}
				t.Run(name, func(t *testing.T) {
					client := &fakeEnqueueClient{}
					call := ToolCall{ToolName: "search_docs", ToolDescription: tt.value, ToolCategory: tt.value}
					if failed {
						call.Error = errors.New("tool failed")
					}
					require.NoError(t, New(client).CaptureToolCall(context.Background(), call))

					properties := []posthog.Properties{requireCapture(t, client.messages[0]).Properties}
					if failed {
						require.Len(t, client.messages, 2)
						properties = append(properties, requireException(t, client.messages[1]).Properties)
					} else {
						require.Len(t, client.messages, 1)
					}
					for _, event := range properties {
						for _, key := range []string{propertyToolDescription, propertyToolCategory} {
							if tt.want == "" {
								assert.NotContains(t, event, key)
								continue
							}
							value, ok := event[key].(string)
							require.True(t, ok, key)
							assert.Equal(t, tt.want, value, key)
							assert.LessOrEqual(t, utf8.RuneCountInString(value), 2048, key)
							assert.True(t, utf8.ValidString(value), key)
						}
					}
				})
			}
		})
	}
}
