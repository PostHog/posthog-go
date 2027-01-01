// Package posthoglaraveltest records the events a Laravel application captures
// in place of sending them:
//
//	func TestCheckoutIsCaptured(t *testing.T) {
//		client := tests.New(t)
//		events := posthoglaraveltest.New(t, client)
//
//		client.Post("/checkout", form).AssertRedirect("/thanks")
//
//		events.AssertCaptured("checkout completed")
//	}
package posthoglaraveltest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	laravel "go.laravel.com"

	"github.com/posthog/posthog-go/posthoglaravel/v2/internal/service"
	"github.com/posthog/posthog-go/v2"
)

// Event is a captured event as it would be sent, with the request context and
// the client's settings applied.
type Event struct {
	// Name is the event's name, such as "$exception".
	Name string
	// DistinctID is who the event is for.
	DistinctID string
	// Properties are the event's properties as JSON decodes them. Groups are
	// in $groups.
	Properties map[string]any
	// Options are the event's capture options, such as process_person_profile.
	Options posthog.Options
}

// Fake records an application's events. It's safe for concurrent use.
type Fake struct {
	t      testing.TB
	mu     sync.Mutex
	events []Event
}

// New replaces the PostHog client of the application that client tests with a
// Fake, even when PostHog is disabled or has no project token. Every capture
// is recorded, including AI ones, feature flags evaluate as missing, and
// nothing reaches PostHog. It panics when the application doesn't list the
// posthoglaravel package.
func New(t testing.TB, client interface{ Context() context.Context }) *Fake {
	t.Helper()
	fake := &Fake{t: t}
	svc := laravel.ServicesOf[*service.Service](client.Context())

	cfg := svc.Config
	cfg.Disabled = false
	cfg.Transport = offline{}
	cfg.SecretKey, cfg.PersonalApiKey = "", ""
	cfg.WorkloadIdentity, cfg.FlagDefinitionCacheProvider = nil, nil
	before := cfg.BeforeSend
	cfg.BeforeSend = func(msg posthog.Message) posthog.Message {
		if before != nil {
			if msg = before(msg); msg == nil {
				return nil
			}
		}
		fake.record(msg)
		return nil
	}
	cfg.Logger = discard{}
	recorder, err := posthog.NewWithConfig("phc_fake", cfg)
	if err != nil {
		t.Fatalf("posthoglaraveltest: %v", err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	svc.Replace(recorder)
	return fake
}

func (f *Fake) record(msg posthog.Message) {
	var sent struct {
		Event      string         `json:"event"`
		DistinctID string         `json:"distinct_id"`
		Properties map[string]any `json:"properties"`
	}
	data, err := json.Marshal(msg.APIfy())
	if err == nil {
		err = json.Unmarshal(data, &sent)
	}
	if err != nil {
		f.t.Errorf("posthoglaraveltest: a captured %T can't be encoded: %v", msg, err)
		return
	}
	event := Event{Name: sent.Event, DistinctID: sent.DistinctID, Properties: sent.Properties, Options: optionsOf(msg)}
	if event.DistinctID == "" {
		event.DistinctID, _ = sent.Properties["distinct_id"].(string)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func optionsOf(msg posthog.Message) posthog.Options {
	switch m := msg.(type) {
	case posthog.Capture:
		return m.Options
	case posthog.Exception:
		return m.Options
	case posthog.Identify:
		return m.Options
	case posthog.Alias:
		return m.Options
	case posthog.GroupIdentify:
		return m.Options
	}
	return nil
}

// Events returns every captured event, oldest first.
func (f *Fake) Events() []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// Captured returns the captured events named name.
func (f *Fake) Captured(name string) []Event {
	return slices.DeleteFunc(f.Events(), func(event Event) bool { return event.Name != name })
}

// AssertCaptured fails the test unless an event named name was captured.
func (f *Fake) AssertCaptured(name string) {
	f.t.Helper()
	if len(f.Captured(name)) == 0 {
		f.t.Errorf("expected a %q event, captured: %q", name, f.names())
	}
}

// AssertNotCaptured fails the test if an event named name was captured.
func (f *Fake) AssertNotCaptured(name string) {
	f.t.Helper()
	if len(f.Captured(name)) > 0 {
		f.t.Errorf("expected no %q event, captured: %q", name, f.names())
	}
}

// AssertNothingCaptured fails the test if any event was captured.
func (f *Fake) AssertNothingCaptured() {
	f.t.Helper()
	if names := f.names(); len(names) > 0 {
		f.t.Errorf("expected no events, captured: %q", names)
	}
}

func (f *Fake) names() []string {
	var names []string
	for _, event := range f.Events() {
		names = append(names, event.Name)
	}
	return names
}

// offline answers feature flag requests without any flags.
type offline struct{}

func (offline) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"flags":{}}`)),
		Request:    r,
	}, nil
}

// discard drops the client's warning about every message its hook dropped.
type discard struct{}

func (discard) Debugf(string, ...interface{}) {}
func (discard) Logf(string, ...interface{})   {}
func (discard) Warnf(string, ...interface{})  {}
func (discard) Errorf(string, ...interface{}) {}
