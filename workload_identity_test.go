package posthog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const workloadTestDefinitions = `{
	"flags": [{"key": "beta", "active": true, "filters": {"groups": [{"properties": [], "rollout_percentage": 100}]}}],
	"group_type_mapping": {},
	"cohorts": {}
}`

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// workloadServer serves the token exchange, the flag definitions and capture.
// By default the nth exchange issues "access-n" for 600 seconds and the
// definitions endpoint answers 200.
type workloadServer struct {
	*httptest.Server

	mu              sync.Mutex
	exchanges       []*http.Request
	exchangeForms   []url.Values
	definitionAuths []string
	captureAuths    []string

	exchange    func(n int, w http.ResponseWriter)
	definitions func(n int, auth string, w http.ResponseWriter)
}

func newWorkloadServer(t *testing.T) *workloadServer {
	t.Helper()
	s := &workloadServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth/token":
			_ = r.ParseForm()
			s.mu.Lock()
			s.exchanges = append(s.exchanges, r)
			s.exchangeForms = append(s.exchangeForms, r.PostForm)
			n, respond := len(s.exchanges), s.exchange
			s.mu.Unlock()
			if respond != nil {
				respond(n, w)
				return
			}
			writeWorkloadToken(w, fmt.Sprintf("access-%d", n), 600)
		case strings.HasPrefix(r.URL.Path, "/flags/definitions"):
			auth := r.Header.Get("Authorization")
			s.mu.Lock()
			s.definitionAuths = append(s.definitionAuths, auth)
			n, respond := len(s.definitionAuths), s.definitions
			s.mu.Unlock()
			if respond != nil {
				respond(n, auth, w)
				return
			}
			_, _ = w.Write([]byte(workloadTestDefinitions))
		case strings.HasPrefix(r.URL.Path, capturePath):
			s.mu.Lock()
			s.captureAuths = append(s.captureAuths, r.Header.Get("Authorization"))
			s.mu.Unlock()
			serveCaptureOK(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *workloadServer) exchangeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.exchanges)
}

func (s *workloadServer) subjectTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var tokens []string
	for _, form := range s.exchangeForms {
		tokens = append(tokens, form.Get("subject_token"))
	}
	return tokens
}

func (s *workloadServer) definitionAuthorizations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.definitionAuths...)
}

func writeWorkloadToken(w http.ResponseWriter, token string, expiresIn int) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"access_token": %q, "issued_token_type": "urn:ietf:params:oauth:token-type:access_token", "token_type": "Bearer", "expires_in": %d}`, token, expiresIn)
}

func writeWorkloadError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func staticSubjectToken(token string) SubjectTokenFunc {
	return func(context.Context, string) (string, error) { return token, nil }
}

type workloadEvents struct {
	mu     sync.Mutex
	events []WorkloadExchangeEvent
}

func (e *workloadEvents) record(event WorkloadExchangeEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *workloadEvents) last(t *testing.T) WorkloadExchangeEvent {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.NotEmpty(t, e.events)
	return e.events[len(e.events)-1]
}

type workloadSourceOptions struct {
	subjectToken SubjectTokenFunc
	random       float64
	logger       Logger
	events       *workloadEvents
}

func newTestWorkloadSource(t *testing.T, server *workloadServer, clock *fakeClock, opts workloadSourceOptions) *workloadTokenSource {
	t.Helper()
	if opts.subjectToken == nil {
		opts.subjectToken = staticSubjectToken("oidc-token")
	}
	if opts.logger == nil {
		opts.logger = testLogger{}
	}
	identity := &WorkloadIdentity{ProjectID: 42, SubjectToken: opts.subjectToken, ExchangeHost: server.URL}
	if opts.events != nil {
		identity.OnExchange = opts.events.record
	}
	config := Config{
		Endpoint:             server.URL,
		AllowInsecureAppHost: true,
		WorkloadIdentity:     identity,
		Logger:               opts.logger,
		now:                  clock.now,
	}
	require.NoError(t, config.Validate())
	source := newWorkloadTokenSource(makeConfig(config), http.Client{})
	source.random = func() float64 { return opts.random }
	return source
}

func newWorkloadTestPoller(t *testing.T, server *workloadServer, source *workloadTokenSource) *FeatureFlagsPoller {
	t.Helper()
	poller := newTestPoller(t, server.URL)
	poller.personalApiKey = ""
	poller.workloadTokens = source
	return poller
}

func TestWorkloadIdentity_ClientFetchesDefinitionsWithExchangedToken(t *testing.T) {
	server := newWorkloadServer(t)
	var audiences []string
	var audienceMu sync.Mutex

	client, err := NewWithConfig("test-api-key", Config{
		Endpoint:             server.URL,
		AllowInsecureAppHost: true,
		BatchSize:            1,
		WorkloadIdentity: &WorkloadIdentity{
			ProjectID:    42,
			ExchangeHost: server.URL,
			SubjectToken: func(_ context.Context, audience string) (string, error) {
				audienceMu.Lock()
				defer audienceMu.Unlock()
				audiences = append(audiences, audience)
				return "oidc-token", nil
			},
		},
	})
	require.NoError(t, err)

	require.NoError(t, client.(FlagReloader).ReloadFeatureFlagsWithContext(context.Background()))
	enabled, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "beta", DistinctId: "user-1", OnlyEvaluateLocally: true})
	require.NoError(t, err)
	require.Equal(t, true, enabled)
	require.NoError(t, client.Enqueue(Capture{DistinctId: "user-1", Event: "signed up"}))
	require.NoError(t, client.Close())

	require.Equal(t, 1, server.exchangeCount(), "the second fetch reuses the token")
	exchange := server.exchanges[0]
	require.Equal(t, http.MethodPost, exchange.Method)
	require.Equal(t, "application/x-www-form-urlencoded", exchange.Header.Get("Content-Type"))
	require.Equal(t, url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {"oidc-token"},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
		"resource":           {server.URL + "/api/projects/42"},
	}, server.exchangeForms[0])
	require.Equal(t, []string{server.URL}, audiences)
	require.Equal(t, []string{"Bearer access-1", "Bearer access-1"}, server.definitionAuthorizations())

	server.mu.Lock()
	defer server.mu.Unlock()
	require.NotEmpty(t, server.captureAuths)
	for _, auth := range server.captureAuths {
		require.Equal(t, "Bearer test-api-key", auth)
	}
}

func TestWorkloadTokenSource_RefreshesWhenTwentyPercentOfLifeIsLeft(t *testing.T) {
	cases := []struct {
		name         string
		expiresIn    int
		random       float64
		refreshAfter time.Duration
	}{
		{name: "20% of the life", expiresIn: 600, random: 0, refreshAfter: 480 * time.Second},
		{name: "jitter of 10% of the life", expiresIn: 600, random: 1, refreshAfter: 420 * time.Second},
		{name: "60 second minimum", expiresIn: 100, random: 0, refreshAfter: 40 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newWorkloadServer(t)
			server.exchange = func(n int, w http.ResponseWriter) {
				writeWorkloadToken(w, fmt.Sprintf("access-%d", n), tc.expiresIn)
			}
			clock := newFakeClock()
			source := newTestWorkloadSource(t, server, clock, workloadSourceOptions{random: tc.random})

			token, err := source.accessToken(context.Background())
			require.NoError(t, err)
			require.Equal(t, "access-1", token)

			clock.advance(tc.refreshAfter - time.Second)
			token, err = source.accessToken(context.Background())
			require.NoError(t, err)
			require.Equal(t, "access-1", token)
			require.Equal(t, 1, server.exchangeCount())

			clock.advance(2 * time.Second)
			token, err = source.accessToken(context.Background())
			require.NoError(t, err)
			require.Equal(t, "access-2", token)
			require.Equal(t, 2, server.exchangeCount())
		})
	}
}

func TestWorkloadTokenSource_ConcurrentCallersShareOneExchange(t *testing.T) {
	server := newWorkloadServer(t)
	release := make(chan struct{})
	var subjectCalls atomic.Int32
	source := newTestWorkloadSource(t, server, newFakeClock(), workloadSourceOptions{
		subjectToken: func(context.Context, string) (string, error) {
			subjectCalls.Add(1)
			<-release
			return "oidc-token", nil
		},
	})

	const callers = 10
	var started, done sync.WaitGroup
	tokens := make([]string, callers)
	errs := make([]error, callers)
	started.Add(callers)
	done.Add(callers)
	for i := range callers {
		go func() {
			defer done.Done()
			started.Done()
			tokens[i], errs[i] = source.accessToken(context.Background())
		}()
	}
	started.Wait()
	// Gives callers time to reach the exchange, so a missing single-flight
	// guard shows up as extra subject token reads. Passing does not depend on it.
	time.Sleep(50 * time.Millisecond)
	close(release)
	done.Wait()

	require.Equal(t, int32(1), subjectCalls.Load())
	require.Equal(t, 1, server.exchangeCount())
	for i := range callers {
		require.NoError(t, errs[i])
		require.Equal(t, "access-1", tokens[i])
	}
}

func TestWorkloadIdentity_UnauthorizedDefinitionsRequest(t *testing.T) {
	t.Run("drops the token, exchanges once and retries once", func(t *testing.T) {
		server := newWorkloadServer(t)
		server.definitions = func(_ int, auth string, w http.ResponseWriter) {
			if auth == "Bearer access-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(workloadTestDefinitions))
		}
		poller := newWorkloadTestPoller(t, server, newTestWorkloadSource(t, server, newFakeClock(), workloadSourceOptions{}))

		require.NoError(t, poller.fetchNewFeatureFlags())

		require.Equal(t, 2, server.exchangeCount())
		require.Equal(t, []string{"Bearer access-1", "Bearer access-2"}, server.definitionAuthorizations())
		require.Len(t, poller.state.Load().featureFlags, 1)
	})

	t.Run("gives up after one retry", func(t *testing.T) {
		server := newWorkloadServer(t)
		server.definitions = func(_ int, _ string, w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnauthorized)
		}
		poller := newWorkloadTestPoller(t, server, newTestWorkloadSource(t, server, newFakeClock(), workloadSourceOptions{}))

		require.Error(t, poller.fetchNewFeatureFlags())

		require.Equal(t, 2, server.exchangeCount())
		require.Equal(t, []string{"Bearer access-1", "Bearer access-2"}, server.definitionAuthorizations())
	})
}

func TestWorkloadIdentity_FailedExchangeKeepsDefinitionsAndValidToken(t *testing.T) {
	server := newWorkloadServer(t)
	clock := newFakeClock()
	events := &workloadEvents{}
	poller := newWorkloadTestPoller(t, server, newTestWorkloadSource(t, server, clock, workloadSourceOptions{events: events}))
	require.NoError(t, poller.fetchNewFeatureFlags())
	require.Equal(t, clock.now().Add(600*time.Second), events.last(t).ExpiresAt)

	server.exchange = func(_ int, w http.ResponseWriter) {
		writeWorkloadError(w, http.StatusServiceUnavailable, `{"error": "temporarily_unavailable", "error_code": "workload_provider_unavailable", "error_description": "Try again in a minute."}`)
	}

	clock.advance(500 * time.Second)
	require.NoError(t, poller.fetchNewFeatureFlags())

	require.Equal(t, 2, server.exchangeCount())
	require.Equal(t, []string{"Bearer access-1", "Bearer access-1"}, server.definitionAuthorizations())
	require.Equal(t, WorkloadServerError, events.last(t).Err.Code)

	clock.advance(101 * time.Second)
	err := poller.fetchNewFeatureFlags()

	var werr *WorkloadIdentityError
	require.ErrorAs(t, err, &werr)
	require.Equal(t, WorkloadServerError, werr.Code)
	require.Equal(t, 3, server.exchangeCount())
	require.Len(t, server.definitionAuthorizations(), 2, "no definitions request without a valid token")
	require.Len(t, poller.state.Load().featureFlags, 1, "the definitions from before the failure stay in use")
}

func TestWorkloadTokenSource_ClassifiesFailedExchanges(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		header     http.Header
		body       string
		code       WorkloadIdentityErrorCode
		terminal   bool
		retryAfter time.Duration
		message    string
		details    map[string]any
	}{
		{
			name:       "no matching policy",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_code": "workload_no_matching_policy", "error_description": "No workload trust policy in project 42 matches this workload.", "project_id": 42}`,
			code:       WorkloadNoMatchingPolicy,
			terminal:   true,
			retryAfter: 5 * time.Minute,
			message:    "No workload trust policy in project 42 matches this workload.",
			details:    map[string]any{"project_id": float64(42)},
		},
		{
			name:       "policy request pending",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_code": "workload_policy_request_pending", "error_description": "Waiting for approval.", "approval_url": "https://posthog.example.com/approve"}`,
			code:       WorkloadNoMatchingPolicy,
			terminal:   true,
			retryAfter: 5 * time.Minute,
			message:    "Waiting for approval.",
			details:    map[string]any{"approval_url": "https://posthog.example.com/approve"},
		},
		{
			name:       "issuer not trusted",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_code": "workload_issuer_not_allowed", "error_description": "Tokens from this issuer aren't accepted."}`,
			code:       WorkloadIssuerNotTrusted,
			terminal:   true,
			retryAfter: 5 * time.Minute,
		},
		{
			name:       "audience mismatch",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_code": "workload_audience_mismatch", "error_description": "The OIDC token's audience must be https://us.posthog.com."}`,
			code:       WorkloadAudienceMismatch,
			terminal:   true,
			retryAfter: 5 * time.Minute,
		},
		{
			name:       "invalid grant without a PostHog code",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_description": "Bad token."}`,
			code:       WorkloadExchangeRejected,
			terminal:   true,
			retryAfter: 5 * time.Minute,
		},
		{
			name:       "expired subject token",
			status:     http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_code": "workload_token_invalid", "error_description": "The OIDC token has expired."}`,
			code:       WorkloadSubjectTokenExpired,
			retryAfter: time.Second,
		},
		{
			name:       "rate limited",
			status:     http.StatusTooManyRequests,
			header:     http.Header{"Retry-After": {"120"}},
			body:       `{"error": "temporarily_unavailable", "error_code": "workload_rate_limited", "error_description": "Try again in 120 seconds.", "retry_after": 120}`,
			code:       WorkloadRateLimited,
			retryAfter: 120 * time.Second,
		},
		{
			name:       "server error",
			status:     http.StatusBadGateway,
			body:       `<html>bad gateway</html>`,
			code:       WorkloadServerError,
			retryAfter: time.Second,
			message:    "the token exchange returned 502 Bad Gateway",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newWorkloadServer(t)
			server.exchange = func(_ int, w http.ResponseWriter) {
				for key, values := range tc.header {
					w.Header()[key] = values
				}
				writeWorkloadError(w, tc.status, tc.body)
			}
			clock := newFakeClock()
			events := &workloadEvents{}
			source := newTestWorkloadSource(t, server, clock, workloadSourceOptions{random: 0.5, events: events})

			_, err := source.accessToken(context.Background())

			var werr *WorkloadIdentityError
			require.ErrorAs(t, err, &werr)
			require.Equal(t, tc.code, werr.Code)
			require.Equal(t, tc.terminal, werr.Terminal)
			require.Equal(t, tc.status, werr.StatusCode)
			if tc.message != "" {
				require.Equal(t, tc.message, werr.Message)
			}
			if tc.details != nil {
				require.Equal(t, tc.details["project_id"], werr.Details["project_id"])
				require.Equal(t, tc.details["approval_url"], werr.Details["approval_url"])
			}
			event := events.last(t)
			require.Same(t, werr, event.Err)
			require.Equal(t, clock.now().Add(tc.retryAfter), event.NextRetry)
		})
	}

	t.Run("network error", func(t *testing.T) {
		server := newWorkloadServer(t)
		source := newTestWorkloadSource(t, server, newFakeClock(), workloadSourceOptions{})
		server.Close()

		_, err := source.accessToken(context.Background())

		var werr *WorkloadIdentityError
		require.ErrorAs(t, err, &werr)
		require.Equal(t, WorkloadNetworkError, werr.Code)
		require.False(t, werr.Terminal)
	})
}

func TestWorkloadTokenSource_BacksOff(t *testing.T) {
	t.Run("transient failures back off exponentially up to 5 minutes", func(t *testing.T) {
		server := newWorkloadServer(t)
		server.exchange = func(_ int, w http.ResponseWriter) {
			writeWorkloadError(w, http.StatusInternalServerError, `{"error": "server_error"}`)
		}
		clock := newFakeClock()
		events := &workloadEvents{}
		source := newTestWorkloadSource(t, server, clock, workloadSourceOptions{random: 0.5, events: events})

		var delays []time.Duration
		for range 11 {
			_, err := source.accessToken(context.Background())
			require.Error(t, err)
			delay := events.last(t).NextRetry.Sub(clock.now())
			delays = append(delays, delay)

			clock.advance(delay - time.Millisecond)
			attempts := server.exchangeCount()
			_, err = source.accessToken(context.Background())
			require.Error(t, err)
			require.Equal(t, attempts, server.exchangeCount(), "no exchange before the retry time")
			clock.advance(time.Millisecond)
		}

		require.Equal(t, []time.Duration{
			time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
			32 * time.Second, 64 * time.Second, 128 * time.Second, 256 * time.Second,
			5 * time.Minute, 5 * time.Minute,
		}, delays)
	})

	t.Run("terminal failures retry every 5 minutes and log once", func(t *testing.T) {
		server := newWorkloadServer(t)
		server.exchange = func(n int, w http.ResponseWriter) {
			if n == 4 {
				writeWorkloadToken(w, "access-4", 600)
				return
			}
			writeWorkloadError(w, http.StatusBadRequest, `{"error": "invalid_grant", "error_code": "workload_no_matching_policy", "error_description": "No workload trust policy matches."}`)
		}
		var errorLogs []string
		var logMu sync.Mutex
		logger := testLogger{errorf: func(format string, args ...interface{}) {
			logMu.Lock()
			defer logMu.Unlock()
			errorLogs = append(errorLogs, fmt.Sprintf(format, args...))
		}}
		clock := newFakeClock()
		source := newTestWorkloadSource(t, server, clock, workloadSourceOptions{logger: logger})

		for range 3 {
			_, err := source.accessToken(context.Background())
			require.Error(t, err)
			clock.advance(5 * time.Minute)
		}
		require.Equal(t, 3, server.exchangeCount())
		require.Len(t, errorLogs, 1)
		require.Contains(t, errorLogs[0], "No workload trust policy matches.")

		token, err := source.accessToken(context.Background())
		require.NoError(t, err)
		require.Equal(t, "access-4", token)
	})
}

func TestFileSubjectToken(t *testing.T) {
	t.Run("reads the file on every exchange", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(path, []byte("oidc-1\n"), 0o600))
		server := newWorkloadServer(t)
		clock := newFakeClock()
		source := newTestWorkloadSource(t, server, clock, workloadSourceOptions{subjectToken: FileSubjectToken(path)})

		_, err := source.accessToken(context.Background())
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte("  oidc-2  "), 0o600))
		clock.advance(10 * time.Minute)
		_, err = source.accessToken(context.Background())
		require.NoError(t, err)

		require.Equal(t, []string{"oidc-1", "oidc-2"}, server.subjectTokens())
	})

	for _, tc := range []struct {
		name    string
		content *string
		message string
	}{
		{name: "missing file", message: "check that the token volume is mounted at this path"},
		{name: "empty file", content: Ptr(" \n"), message: "for audience"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if tc.content != nil {
				require.NoError(t, os.WriteFile(path, []byte(*tc.content), 0o600))
			}
			server := newWorkloadServer(t)
			source := newTestWorkloadSource(t, server, newFakeClock(), workloadSourceOptions{subjectToken: FileSubjectToken(path)})

			_, err := source.accessToken(context.Background())

			var werr *WorkloadIdentityError
			require.ErrorAs(t, err, &werr)
			require.Equal(t, WorkloadSubjectTokenUnavailable, werr.Code)
			require.Contains(t, werr.Message, path)
			require.Contains(t, werr.Message, tc.message)
			require.Zero(t, server.exchangeCount())
		})
	}
}

func TestGCPSubjectToken(t *testing.T) {
	var requests []*http.Request
	status := http.StatusOK
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r)
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, "gcp-identity-token")
		} else {
			_, _ = io.WriteString(w, "service account not found")
		}
	}))
	defer metadata.Close()
	previous := gcpMetadataBaseURL
	gcpMetadataBaseURL = metadata.URL
	defer func() { gcpMetadataBaseURL = previous }()
	source := GCPSubjectToken()

	token, err := source(context.Background(), "https://eu.posthog.com")
	require.NoError(t, err)
	require.Equal(t, "gcp-identity-token", token)
	require.Len(t, requests, 1)
	require.Equal(t, http.MethodGet, requests[0].Method)
	require.Equal(t, "/computeMetadata/v1/instance/service-accounts/default/identity", requests[0].URL.Path)
	require.Equal(t, "audience=https%3A%2F%2Feu.posthog.com", requests[0].URL.RawQuery)
	require.Equal(t, "Google", requests[0].Header.Get("Metadata-Flavor"))

	status = http.StatusNotFound
	_, err = source(context.Background(), "https://eu.posthog.com")
	require.ErrorContains(t, err, "404")
	require.ErrorContains(t, err, "service account")
}

func TestNewWithConfig_WorkloadIdentity(t *testing.T) {
	subject := staticSubjectToken("oidc-token")

	t.Run("rejects invalid settings", func(t *testing.T) {
		cases := []struct {
			name   string
			config Config
			field  string
		}{
			{
				name:   "with a secret key",
				config: Config{SecretKey: "phs_key", WorkloadIdentity: &WorkloadIdentity{ProjectID: 1, SubjectToken: subject}},
				field:  "WorkloadIdentity",
			},
			{
				name:   "with a personal API key",
				config: Config{PersonalApiKey: "phx_key", WorkloadIdentity: &WorkloadIdentity{ProjectID: 1, SubjectToken: subject}},
				field:  "WorkloadIdentity",
			},
			{
				name:   "without a project ID",
				config: Config{WorkloadIdentity: &WorkloadIdentity{SubjectToken: subject}},
				field:  "WorkloadIdentity.ProjectID",
			},
			{
				name:   "with a negative project ID",
				config: Config{WorkloadIdentity: &WorkloadIdentity{ProjectID: -1, SubjectToken: subject}},
				field:  "WorkloadIdentity.ProjectID",
			},
			{
				name:   "without a subject token source",
				config: Config{WorkloadIdentity: &WorkloadIdentity{ProjectID: 1}},
				field:  "WorkloadIdentity.SubjectToken",
			},
			{
				name:   "with a self-hosted endpoint and no exchange host",
				config: Config{Endpoint: "https://posthog.example.com", WorkloadIdentity: &WorkloadIdentity{ProjectID: 1, SubjectToken: subject}},
				field:  "WorkloadIdentity.ExchangeHost",
			},
			{
				name:   "with an http exchange host",
				config: Config{WorkloadIdentity: &WorkloadIdentity{ProjectID: 1, SubjectToken: subject, ExchangeHost: "http://posthog.example.com"}},
				field:  "WorkloadIdentity.ExchangeHost",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client, err := NewWithConfig("test-api-key", tc.config)

				require.Nil(t, client)
				var configErr ConfigError
				require.True(t, errors.As(err, &configErr), "expected a ConfigError, got %v", err)
				require.Equal(t, tc.field, configErr.Field)
			})
		}
	})

	t.Run("derives the exchange host", func(t *testing.T) {
		cases := []struct {
			name         string
			config       Config
			exchangeHost string
			host         string
		}{
			{name: "default endpoint", config: Config{}, host: "https://us.posthog.com"},
			{name: "EU endpoint", config: Config{Endpoint: "https://eu.i.posthog.com"}, host: "https://eu.posthog.com"},
			{name: "app host", config: Config{Endpoint: "https://proxy.example.com", AppHost: "https://posthog.example.com"}, host: "https://posthog.example.com"},
			{name: "exchange host over app host", config: Config{AppHost: "https://eu.posthog.com"}, exchangeHost: "https://posthog.example.com/", host: "https://posthog.example.com"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				config := tc.config
				config.WorkloadIdentity = &WorkloadIdentity{ProjectID: 1, SubjectToken: subject, ExchangeHost: tc.exchangeHost}
				require.NoError(t, config.Validate())
				require.Equal(t, tc.host, config.workloadExchangeHost())
			})
		}
	})
}
