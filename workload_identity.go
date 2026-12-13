package posthog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SubjectTokenFunc returns a fresh OIDC token from the platform the app runs
// on, issued for audience. The SDK calls it on every exchange and never caches
// the result.
type SubjectTokenFunc func(ctx context.Context, audience string) (string, error)

// WorkloadIdentity configures local evaluation to fetch flag definitions with
// a short-lived PostHog token instead of a long-lived SecretKey. The SDK
// exchanges the platform's OIDC token for a PostHog token at the exchange host
// and refreshes it before it expires. A project admin must add a workload
// trust policy that matches the workload. Event capture and remote flag
// evaluation keep using the project API key.
type WorkloadIdentity struct {
	// ProjectID is the ID of the PostHog project the token is for.
	ProjectID int

	// SubjectToken returns the platform's OIDC token. Use FileSubjectToken for
	// a token the platform writes to a file, such as a Kubernetes projected
	// service account token, or GCPSubjectToken on Google Cloud.
	SubjectToken SubjectTokenFunc

	// ExchangeHost is the PostHog app host that exchanges tokens, such as
	// https://posthog.example.com. The SDK also asks SubjectToken for a token
	// with this audience. If empty, it is Config.AppHost, or the app host of a
	// PostHog Cloud Endpoint: https://us.posthog.com for us.i.posthog.com and
	// https://eu.posthog.com for eu.i.posthog.com. Set it for a self-hosted
	// PostHog. It must be an origin without a path, and use https unless
	// Config.AllowInsecureAppHost is set.
	ExchangeHost string

	// OnExchange, if set, is called after every exchange with its outcome,
	// for logs and metrics. It runs on the goroutine that fetches flag
	// definitions, so it must not block.
	OnExchange func(WorkloadExchangeEvent)
}

// WorkloadExchangeEvent is the outcome of one workload token exchange.
type WorkloadExchangeEvent struct {
	// ExpiresAt is when the new PostHog token expires. Zero when the exchange failed.
	ExpiresAt time.Time

	// Err is why the exchange failed, or nil when it succeeded.
	Err *WorkloadIdentityError

	// NextRetry is the earliest time the SDK exchanges again after a
	// failure. Zero when the exchange succeeded.
	NextRetry time.Time
}

// WorkloadIdentityErrorCode identifies why a workload token exchange failed.
// It is PostHog's error code when PostHog sent one, so it can hold codes that
// are not listed here. The constants are the SDK's own codes, used when
// PostHog sent none.
type WorkloadIdentityErrorCode string

const (
	// WorkloadSubjectTokenUnavailable means SubjectToken returned an error or
	// an empty token, such as a token file that is missing because its volume
	// is not mounted.
	WorkloadSubjectTokenUnavailable WorkloadIdentityErrorCode = "subject_token_unavailable"

	// WorkloadNetworkError means the exchange request did not get a response,
	// for example because it timed out.
	WorkloadNetworkError WorkloadIdentityErrorCode = "network_error"

	// WorkloadRateLimited means PostHog answered 429 Too Many Requests.
	WorkloadRateLimited WorkloadIdentityErrorCode = "rate_limited"

	// WorkloadServerError means PostHog answered with a 5xx status, or with a
	// token the SDK could not read.
	WorkloadServerError WorkloadIdentityErrorCode = "server_error"

	// WorkloadExchangeRejected means PostHog refused the exchange with
	// another status.
	WorkloadExchangeRejected WorkloadIdentityErrorCode = "exchange_rejected"
)

// WorkloadIdentityError describes a failed workload token exchange.
type WorkloadIdentityError struct {
	// Code is the error_code of PostHog's error response, or its OAuth error
	// when it has no error_code. When PostHog sent neither, Code is one of
	// the SDK's codes, such as WorkloadNetworkError.
	Code WorkloadIdentityErrorCode

	// Terminal reports that PostHog refused the exchange with a status other
	// than 429 or 5xx, so retrying soon will not help until something
	// changes, such as a trust policy or the platform's token configuration.
	// The SDK retries a terminal failure every 5 minutes and any other
	// failure with exponential backoff.
	Terminal bool

	// Message is PostHog's error_description, or the SDK's description when
	// PostHog sent none.
	Message string

	// StatusCode is the HTTP status of the exchange response, or 0 when there
	// was none.
	StatusCode int

	// Details holds the other fields of PostHog's error response as sent,
	// such as the project ID or the link to approve a pending trust policy
	// request.
	Details map[string]any

	// Err is the underlying error, such as the error SubjectToken returned.
	Err error

	retryAfter time.Duration
}

// Error returns the code and message of the failure.
func (e *WorkloadIdentityError) Error() string {
	return fmt.Sprintf("posthog workload identity: %s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying error.
func (e *WorkloadIdentityError) Unwrap() error {
	return e.Err
}

// FileSubjectToken returns a SubjectTokenFunc that reads the token from the
// file at path on every call and trims surrounding whitespace, so a token the
// platform rotates in place is always current.
func FileSubjectToken(path string) SubjectTokenFunc {
	return func(_ context.Context, audience string) (string, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("subject token file %s does not exist; check that the token volume is mounted at this path: %w", path, err)
		}
		if err != nil {
			return "", fmt.Errorf("read subject token file %s: %w", path, err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("subject token file %s is empty; check that the token volume is mounted and that the platform issues a token for audience %s", path, audience)
		}
		return token, nil
	}
}

var gcpMetadataBaseURL = "http://metadata.google.internal"

// GCPSubjectToken returns a SubjectTokenFunc that requests an identity token
// for the workload's service account from the Google Cloud metadata server.
func GCPSubjectToken() SubjectTokenFunc {
	base := gcpMetadataBaseURL
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The metadata server is only reachable directly, never through an HTTP proxy.
	transport.Proxy = nil
	client := &http.Client{Transport: transport}

	return func(ctx context.Context, audience string) (string, error) {
		u := base + "/computeMetadata/v1/instance/service-accounts/default/identity?audience=" + url.QueryEscape(audience)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", fmt.Errorf("create GCP metadata request: %w", err)
		}
		req.Header.Set("Metadata-Flavor", "Google")

		res, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("request an identity token from the GCP metadata server; check that the app runs on Google Cloud: %w", err)
		}
		defer res.Body.Close()

		body, err := io.ReadAll(io.LimitReader(res.Body, maxWorkloadResponseBytes))
		if err != nil {
			return "", fmt.Errorf("read the GCP metadata server's identity token: %w", err)
		}
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the GCP metadata server returned %s for an identity token; check that a service account is attached to the workload: %s", res.Status, strings.TrimSpace(string(body)))
		}
		token := strings.TrimSpace(string(body))
		if token == "" {
			return "", errors.New("the GCP metadata server returned an empty identity token")
		}
		return token, nil
	}
}

const (
	workloadGrantType        = "urn:ietf:params:oauth:grant-type:token-exchange"
	workloadSubjectTokenType = "urn:ietf:params:oauth:token-type:jwt"

	// workloadRefreshFraction and workloadMinRefreshMargin set how much of a
	// token's life is left when the SDK refreshes it.
	workloadRefreshFraction  = 0.2
	workloadMinRefreshMargin = time.Minute
	workloadRefreshJitter    = 0.1

	workloadBackoffBase           = time.Second
	workloadMaxBackoff            = 5 * time.Minute
	workloadTerminalRetryInterval = 5 * time.Minute
	workloadMaxRetryAfter         = time.Hour

	// workloadUnauthorizedExchangeInterval limits how often a 401 on the
	// definitions request makes the SDK exchange for a new token, so a token
	// PostHog keeps refusing does not cost an exchange on every poll.
	workloadUnauthorizedExchangeInterval = 5 * time.Minute

	workloadExchangeTimeout = 10 * time.Second

	maxWorkloadResponseBytes = 64 << 10
)

// workloadTokenSource exchanges the platform's OIDC token for a PostHog token
// and caches it until it is due for a refresh.
type workloadTokenSource struct {
	projectID    int
	subjectToken SubjectTokenFunc
	host         string
	http         http.Client
	logger       Logger
	onExchange   func(WorkloadExchangeEvent)
	now          func() time.Time
	random       func() float64

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	refreshAt time.Time
	retryAt   time.Time
	failures  int
	lastErr   *WorkloadIdentityError
	// loggedTerminal is the last terminal failure logged, so a failure that
	// repeats every retry is logged once.
	loggedTerminal string
	inflight       *workloadExchange
	unauthorizedAt time.Time
}

type workloadExchange struct {
	done  chan struct{}
	token string
	err   error
}

func newWorkloadTokenSource(c Config, httpClient http.Client) *workloadTokenSource {
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &workloadTokenSource{
		projectID:    c.WorkloadIdentity.ProjectID,
		subjectToken: c.WorkloadIdentity.SubjectToken,
		host:         c.workloadExchangeHost(),
		http:         httpClient,
		logger:       c.Logger,
		onExchange:   c.WorkloadIdentity.OnExchange,
		now:          c.now,
		random:       rand.Float64,
	}
}

// accessToken returns the cached token, or exchanges for a new one when the
// cached one is due for a refresh. A failed exchange returns the cached token
// while it is still valid.
func (s *workloadTokenSource) accessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	now := s.now()
	if s.token != "" && now.Before(s.refreshAt) {
		token := s.token
		s.mu.Unlock()
		return token, nil
	}
	if call := s.inflight; call != nil {
		s.mu.Unlock()
		return call.wait(ctx)
	}
	if now.Before(s.retryAt) {
		defer s.mu.Unlock()
		if s.token != "" && now.Before(s.expiresAt) {
			return s.token, nil
		}
		return "", s.lastErr
	}
	call := &workloadExchange{done: make(chan struct{})}
	s.inflight = call
	s.mu.Unlock()

	token, expiresIn, werr := s.exchange(ctx)

	s.mu.Lock()
	s.inflight = nil
	now = s.now()
	var event WorkloadExchangeEvent
	var logTerminal bool
	if werr == nil {
		s.setToken(token, expiresIn, now)
		s.failures, s.retryAt, s.lastErr, s.loggedTerminal = 0, time.Time{}, nil, ""
		call.token = token
		event.ExpiresAt = s.expiresAt
	} else {
		s.failures++
		s.retryAt = now.Add(s.retryDelay(werr))
		s.lastErr = werr
		if s.token != "" && now.Before(s.expiresAt) {
			call.token = s.token
		} else {
			call.err = werr
		}
		event.Err, event.NextRetry = werr, s.retryAt
		if werr.Terminal {
			key := string(werr.Code) + "\x00" + werr.Message
			logTerminal = key != s.loggedTerminal
			s.loggedTerminal = key
		}
	}
	close(call.done)
	s.mu.Unlock()

	if werr != nil {
		if !werr.Terminal {
			s.logger.Warnf("[FEATURE FLAGS] Workload identity token exchange failed, retrying after %s: %s", event.NextRetry.Format(time.RFC3339), werr)
		} else if logTerminal {
			s.logger.Errorf("[FEATURE FLAGS] Workload identity token exchange failed, retrying every %s: %s", workloadTerminalRetryInterval, werr)
		}
	}
	if s.onExchange != nil {
		s.onExchange(event)
	}
	return call.token, call.err
}

func (call *workloadExchange) wait(ctx context.Context) (string, error) {
	select {
	case <-call.done:
		return call.token, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// setToken caches a token. The refresh point comes earlier by a random part of
// the token's life, so the replicas of a service that started together do not
// all exchange at the same moment.
func (s *workloadTokenSource) setToken(token string, lifetime time.Duration, issuedAt time.Time) {
	margin := max(time.Duration(float64(lifetime)*workloadRefreshFraction), workloadMinRefreshMargin)
	jitter := time.Duration(s.random() * workloadRefreshJitter * float64(lifetime))
	s.token = token
	s.expiresAt = issuedAt.Add(lifetime)
	s.refreshAt = s.expiresAt.Add(-margin - jitter)
}

// dropUnauthorized reports whether the definitions request may get a new
// token and retry after PostHog refused token, which it allows once every
// workloadUnauthorizedExchangeInterval. When it does, it drops token if it is
// still the cached one.
func (s *workloadTokenSource) dropUnauthorized(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Before(s.unauthorizedAt.Add(workloadUnauthorizedExchangeInterval)) {
		return false
	}
	s.unauthorizedAt = now
	if s.token == token {
		s.token, s.expiresAt, s.refreshAt = "", time.Time{}, time.Time{}
	}
	return true
}

func (s *workloadTokenSource) retryDelay(err *WorkloadIdentityError) time.Duration {
	if err.Terminal {
		return workloadTerminalRetryInterval
	}
	if err.retryAfter > 0 {
		return min(err.retryAfter, workloadMaxRetryAfter)
	}
	backoff := Backoff{base: workloadBackoffBase, factor: 2, jitter: defaultBackoffJitter, cap: workloadMaxBackoff, random: s.random}
	return backoff.Duration(s.failures - 1)
}

// exchange trades a fresh OIDC token for a PostHog token and returns it with
// its lifetime. One timeout covers both the SubjectToken call and the request.
func (s *workloadTokenSource) exchange(ctx context.Context) (string, time.Duration, *WorkloadIdentityError) {
	ctx, cancel := context.WithTimeout(ctx, workloadExchangeTimeout)
	defer cancel()

	subjectToken, err := s.subjectToken(ctx, s.host)
	if err != nil {
		return "", 0, &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: err.Error(), Err: err}
	}
	subjectToken = strings.TrimSpace(subjectToken)
	if subjectToken == "" {
		return "", 0, &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: "SubjectToken returned an empty token"}
	}

	form := url.Values{
		"grant_type":         {workloadGrantType},
		"subject_token":      {subjectToken},
		"subject_token_type": {workloadSubjectTokenType},
		"resource":           {s.host + "/api/projects/" + strconv.Itoa(s.projectID)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.host+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), Err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", SDKName+"/"+getVersion())

	res, err := s.http.Do(req)
	if err != nil {
		return "", 0, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxWorkloadResponseBytes))
	if err != nil {
		return "", 0, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), StatusCode: res.StatusCode, Err: err}
	}

	if res.StatusCode != http.StatusOK {
		return "", 0, exchangeResponseError(res, body, s.now())
	}

	var issued struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &issued); err != nil || issued.AccessToken == "" || issued.ExpiresIn <= 0 {
		return "", 0, &WorkloadIdentityError{
			Code:       WorkloadServerError,
			Message:    "the token exchange response has no access_token or positive expires_in",
			StatusCode: res.StatusCode,
			Err:        err,
		}
	}
	return issued.AccessToken, time.Duration(issued.ExpiresIn * float64(time.Second)), nil
}

// exchangeResponseError describes a refused exchange from its status and the
// OAuth error body, which PostHog extends with its own error_code and fields.
func exchangeResponseError(res *http.Response, body []byte, now time.Time) *WorkloadIdentityError {
	var fields map[string]any
	_ = json.Unmarshal(body, &fields)
	code, _ := fields["error_code"].(string)
	if code == "" {
		code, _ = fields["error"].(string)
	}
	description, _ := fields["error_description"].(string)
	if description == "" {
		description = "the token exchange returned " + res.Status
	}
	delete(fields, "error")
	delete(fields, "error_code")
	delete(fields, "error_description")
	if len(fields) == 0 {
		fields = nil
	}

	werr := &WorkloadIdentityError{
		Code:       WorkloadIdentityErrorCode(code),
		Message:    description,
		StatusCode: res.StatusCode,
		Details:    fields,
	}
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
		werr.Code = cmp.Or(werr.Code, WorkloadRateLimited)
		werr.retryAfter, _ = parseRetryAfter(res.Header.Get("Retry-After"), now)
	case res.StatusCode >= 500:
		werr.Code = cmp.Or(werr.Code, WorkloadServerError)
		werr.retryAfter, _ = parseRetryAfter(res.Header.Get("Retry-After"), now)
	default:
		werr.Code, werr.Terminal = cmp.Or(werr.Code, WorkloadExchangeRejected), true
	}
	return werr
}
