// Package service holds the PostHog client of one Laravel application, so
// posthoglaraveltest can replace it.
package service

import (
	"log/slog"
	"sync"

	"github.com/posthog/posthog-go/v2"
)

// Service builds its client on first use: Laravel also registers packages when
// it only needs their migrations, and a client starts goroutines.
type Service struct {
	Token  string
	Config posthog.Config

	mu       sync.Mutex
	client   posthog.Client
	replaced bool
}

// Sends reports whether the client delivers what it's given. The application can
// disable and enable a built client at any time.
func (s *Service) Sends() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client, ok := s.client.(posthog.Disabler); ok {
		return client.IsEnabled()
	}
	return !s.Config.Disabled
}

// Client returns the application's client.
func (s *Service) Client() posthog.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		client, err := posthog.NewWithConfig(s.Token, s.Config)
		if err != nil {
			slog.Error("PostHog is disabled because its client couldn't be built", "error", err)
			client, _ = posthog.NewWithConfig("", posthog.Config{Logger: s.Config.Logger})
		}
		s.client = client
	}
	return s.client
}

// Built returns the client, or nil when nothing has used it.
func (s *Service) Built() posthog.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// Replace makes client the application's client.
func (s *Service) Replace(client posthog.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client, s.replaced = client, true
}

// Replaced reports whether a test replaced the client.
func (s *Service) Replaced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replaced
}
