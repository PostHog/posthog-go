package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readReferenceFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "..", "..", "references", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func normalizeFrontmatterTitle(md string) string {
	re := regexp.MustCompile(`(?m)^title:.*$`)
	return re.ReplaceAllString(md, "title: <TITLE>")
}

func extractSection(t *testing.T, md, heading string) string {
	t.Helper()
	lines := strings.Split(md, "\n")
	level := 0
	for level < len(heading) && heading[level] == '#' {
		level++
	}
	start := -1
	for i, line := range lines {
		if line == heading {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatalf("missing heading %q", heading)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "#") {
			continue
		}
		nextLevel := 0
		for nextLevel < len(lines[i]) && lines[i][nextLevel] == '#' {
			nextLevel++
		}
		if nextLevel > 0 && nextLevel <= level && len(lines[i]) > nextLevel && lines[i][nextLevel] == ' ' {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

func stripCodeFencesAndQuotes(section string) string {
	var prose []string
	inFence := false
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ">") {
			continue
		}
		prose = append(prose, trimmed)
	}
	return strings.Join(prose, "\n")
}

func TestGeneratedReferencesMatchExceptTitle(t *testing.T) {
	ref := readReferenceFile(t, "posthog-go-reference.md")
	v2 := readReferenceFile(t, "posthog-go-2.md")

	if normalizeFrontmatterTitle(ref) != normalizeFrontmatterTitle(v2) {
		t.Fatal("references/posthog-go-reference.md and references/posthog-go-2.md differ outside frontmatter title")
	}
}

func TestV1ReferenceHasNoV2Leaks(t *testing.T) {
	v1 := readReferenceFile(t, "posthog-go-1.md")
	for _, v2Only := range []string{
		"github.com/posthog/posthog-go/v2",
		"github.com/posthog/posthog-go/otel/v2",
		"CaptureLocalError",
		"EnqueueAI",
		"NewOptions",
		"DefaultEventOptions",
		"/i/v1/ai/events",
	} {
		if strings.Contains(v1, v2Only) {
			t.Errorf("references/posthog-go-1.md unexpectedly contains v2-only symbol or path %q", v2Only)
		}
	}

	v2 := readReferenceFile(t, "posthog-go-2.md")
	for _, line := range strings.Split(v2, "\n") {
		if strings.Contains(line, "github.com/posthog/posthog-go") &&
			!strings.Contains(line, "github.com/posthog/posthog-go/v2") &&
			!strings.Contains(line, "github.com/posthog/posthog-go/otel/v2") &&
			!strings.Contains(line, "github.com/posthog/posthog-go/posthogmcp") {
			t.Errorf("references/posthog-go-2.md contains non-v2 import path: %s", strings.TrimSpace(line))
		}
	}
}

func TestEverySymbolSectionHasProseDescription(t *testing.T) {
	ref := readReferenceFile(t, "posthog-go-reference.md")
	lines := strings.Split(ref, "\n")
	symbolHeadingRe := regexp.MustCompile("^#{3,4} `")

	var headingLines []int
	for i, line := range lines {
		if symbolHeadingRe.MatchString(line) {
			headingLines = append(headingLines, i)
		}
	}
	if len(headingLines) == 0 {
		t.Fatal("no symbol headings found in posthog-go-reference.md")
	}

	var missing []string
	for idx, start := range headingLines {
		end := len(lines)
		if idx+1 < len(headingLines) {
			end = headingLines[idx+1]
		}
		for i := start + 1; i < end; i++ {
			if strings.HasPrefix(lines[i], "## ") {
				end = i
				break
			}
		}
		section := strings.Join(lines[start+1:end], "\n")
		if stripCodeFencesAndQuotes(section) == "" {
			missing = append(missing, lines[start])
		}
	}

	if len(missing) > 0 {
		t.Fatalf("symbol sections missing prose descriptions:\n%s", strings.Join(missing, "\n"))
	}
}

func TestNoUnescapedAngleBracketsOutsideCode(t *testing.T) {
	ref := readReferenceFile(t, "posthog-go-reference.md")
	inlineCodeRe := regexp.MustCompile("`[^`]*`")
	rawTagRe := regexp.MustCompile(`<[^>]+>`)

	inFence := false
	var bad []string
	for _, line := range strings.Split(ref, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		cleaned := inlineCodeRe.ReplaceAllString(line, "")
		if match := rawTagRe.FindString(cleaned); match != "" {
			bad = append(bad, match+" in: "+line)
		}
	}

	if len(bad) > 0 {
		t.Fatalf("unescaped angle-bracket tags outside code:\n%s", strings.Join(bad, "\n"))
	}
}

func TestCriticalV2ReferenceFactsAndExamples(t *testing.T) {
	ref := readReferenceFile(t, "posthog-go-reference.md")

	gettingStarted := extractSection(t, ref, "## Getting started")
	for _, want := range []string{
		"go get github.com/posthog/posthog-go/v2",
		`"github.com/posthog/posthog-go/v2"`,
		"NewRequestContextMiddleware",
		"FlushWithContext",
		"*posthog.CaptureEventError",
		"*posthog.CaptureRequestError",
		"*posthog.CaptureLocalError",
		"github.com/posthog/posthog-go/otel/v2",
		"github.com/posthog/posthog-go/v2/posthogmcp",
	} {
		if !strings.Contains(gettingStarted, want) {
			t.Errorf("Getting started section missing %q", want)
		}
	}

	configSection := extractSection(t, ref, "### `Config`")
	for _, want := range []string{
		"GetRemoteConfigPayload",
		"BatchUploadTimeout",
		"$ip",
		"CaptureRequestError",
	} {
		if !strings.Contains(configSection, want) {
			t.Errorf("Config section missing %q", want)
		}
	}

	flagResultSection := extractSection(t, ref, "### `Client.GetFeatureFlagResult`")
	for _, want := range []string{"FeatureFlagResult", "ErrFlagNotFound"} {
		if !strings.Contains(flagResultSection, want) {
			t.Errorf("Client.GetFeatureFlagResult section missing %q", want)
		}
	}

	remoteConfigSection := extractSection(t, ref, "### `Client.GetRemoteConfigPayload`")
	if !strings.Contains(remoteConfigSection, "BatchUploadTimeout") {
		t.Error("Client.GetRemoteConfigPayload section missing BatchUploadTimeout reference")
	}

	slogSection := extractSection(t, ref, "### `posthog.NewSlogCaptureHandler`")
	for _, want := range []string{
		"slog.LevelWarn",
		"WithDistinctIDFn",
		"NewRequestContextMiddleware",
	} {
		if !strings.Contains(slogSection, want) {
			t.Errorf("posthog.NewSlogCaptureHandler section missing %q", want)
		}
	}

	for _, heading := range []string{
		"### `Capture`",
		"### `Identify`",
		"### `Alias`",
		"### `GroupIdentify`",
		"### `Client.EvaluateFlags`",
		"#### `posthog.NewDefaultException`",
		"### `posthog.NewSlogCaptureHandler`",
	} {
		section := extractSection(t, ref, heading)
		// Every section starts with its declaration ```go block; verify a second ```go example block exists.
		if strings.Count(section, "```go\n") < 2 {
			t.Errorf("%s section missing a fenced Go example block", heading)
		}
	}
}
