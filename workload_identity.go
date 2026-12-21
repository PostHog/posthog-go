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
// the result. A call that outlives the exchange timeout, ignoring ctx or not,
// fails the exchange, and the SDK starts no other call until it returns. A
// panic in it fails the exchange and never reaches the app.
type SubjectTokenFunc func(ctx context.Context, audience string) (string, error)

// WorkloadIdentity configures local evaluation to fetch flag definitions with
// a short-lived PostHog token instead of a long-lived SecretKey. The SDK
// exchanges the platform's OIDC token for a PostHog token at the exchange host
// and refreshes it before it expires. An organization admin must add a
// trusted workload that matches the workload. Event capture and remote flag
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
	// definitions, so it must not block. A panic in it is logged and does
	// not change the outcome.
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
	// than 200, 429 or 5xx, so retrying soon will not help until something
	// changes, such as a trusted workload or the platform's token configuration.
	// The SDK retries a terminal failure every 5 minutes, a 429 after its
	// Retry-After, and any other failure with exponential backoff.
	Terminal bool

	// Message is PostHog's error_description, or the SDK's description when
	// PostHog sent none.
	Message string

	// StatusCode is the HTTP status of the exchange response, or 0 when there
	// was none.
	StatusCode int

	// Details holds the other fields of PostHog's error response as sent,
	// such as the project ID or the link to approve a pending request for a
	// trusted workload.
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
	return func(context.Context, string) (string, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("subject token file %s does not exist; check that the token volume is mounted and that the path is right: %w", path, err)
		}
		if err != nil {
			return "", fmt.Errorf("read subject token file %s: %w", path, err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("subject token file %s is empty; the platform has not written a token there", path)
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
	client := &http.Client{
		Transport: transport,
		// The metadata server never redirects this request. Following a
		// redirect would send the Metadata-Flavor header to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return func(ctx context.Context, audience string) (string, error) {
		u := base + "/computeMetadata/v1/instance/service-accounts/default/identity?audience=" + url.QueryEscape(audience)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", fmt.Errorf("create GCP metadata request: %w", err)
		}
		req.Header.Set("Metadata-Flavor", "Google")

		res, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("the GCP metadata server could not issue an identity token, which usually means the code is not running on Google Cloud: %w", err)
		}
		defer res.Body.Close()

		body, err := io.ReadAll(io.LimitReader(res.Body, maxWorkloadResponseBytes))
		if err != nil {
			return "", fmt.Errorf("read the GCP metadata server's identity token: %w", err)
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			return "", fmt.Errorf("the GCP metadata server could not issue an identity token (%s), which usually means the code is not running on Google Cloud or has no service account attached: %s", res.Status, strings.TrimSpace(string(body)))
		}
		token := strings.TrimSpace(string(body))
		if token == "" {
			return "", errors.New("the GCP metadata server could not issue an identity token: it returned an empty body, which usually means the code is not running on Google Cloud")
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
	// exchangeTimeout bounds one exchange attempt, the SubjectToken call
	// included.
	exchangeTimeout time.Duration

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	refreshAt time.Time
	retryAt   time.Time
	// failures counts consecutive transient failures, which set the backoff.
	failures int
	lastErr  *WorkloadIdentityError
	// loggedError is the code of the last failure logged at error level, so
	// a failure that repeats every retry is logged once.
	loggedError    string
	inflight       *workloadExchange
	unauthorizedAt time.Time
	// subjectTokenRunning is set while a SubjectToken call that outlived its
	// exchange's timeout has not returned, so a hung source holds at most one
	// goroutine.
	subjectTokenRunning bool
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
		projectID:       c.WorkloadIdentity.ProjectID,
		subjectToken:    c.WorkloadIdentity.SubjectToken,
		host:            c.workloadExchangeHost(),
		http:            httpClient,
		logger:          c.Logger,
		onExchange:      c.WorkloadIdentity.OnExchange,
		now:             c.now,
		random:          rand.Float64,
		exchangeTimeout: workloadExchangeTimeoutFor(c),
	}
}

// workloadExchangeTimeoutFor caps the exchange at FeatureFlagRequestTimeout.
// Flag evaluation waits for the first definitions load, so a slow token source
// or exchange must not hold it longer than a definitions request could.
func workloadExchangeTimeoutFor(c Config) time.Duration {
	if c.FeatureFlagRequestTimeout <= 0 {
		return workloadExchangeTimeout
	}
	return min(workloadExchangeTimeout, c.FeatureFlagRequestTimeout)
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

	issued, werr := s.safeExchange(ctx)

	s.mu.Lock()
	s.inflight = nil
	if werr != nil && ctx.Err() != nil {
		// The caller gave up on the exchange, such as a client shutting down,
		// so nothing failed: it is not logged, reported to OnExchange, or
		// backed off.
		call.err = ctx.Err()
		close(call.done)
		s.mu.Unlock()
		return "", call.err
	}
	now = s.now()
	var event WorkloadExchangeEvent
	var logError bool
	if werr == nil {
		s.setToken(issued.token, issued.lifetime, issued.sentAt)
		s.failures, s.retryAt, s.lastErr, s.loggedError = 0, time.Time{}, nil, ""
		call.token = issued.token
		event.ExpiresAt = s.expiresAt
	} else {
		if !werr.Terminal {
			s.failures++
		}
		s.retryAt = now.Add(s.retryDelay(werr))
		s.lastErr = werr
		if s.token != "" && now.Before(s.expiresAt) {
			call.token = s.token
		} else {
			call.err = werr
		}
		event.Err, event.NextRetry = werr, s.retryAt
		if logsAsError(werr) {
			logError = string(werr.Code) != s.loggedError
			s.loggedError = string(werr.Code)
		}
	}
	close(call.done)
	s.mu.Unlock()

	if werr != nil {
		switch {
		case !logsAsError(werr):
			s.logger.Warnf("[FEATURE FLAGS] Workload identity token exchange failed, retrying after %s: %s", event.NextRetry.Format(time.RFC3339), describeWorkloadError(werr))
		case logError && werr.Terminal:
			s.logger.Errorf("[FEATURE FLAGS] Workload identity token exchange failed, retrying every %s: %s", workloadTerminalRetryInterval, describeWorkloadError(werr))
		case logError:
			s.logger.Errorf("[FEATURE FLAGS] Workload identity token exchange failed, retrying after %s: %s", event.NextRetry.Format(time.RFC3339), describeWorkloadError(werr))
		}
	}
	s.notifyExchange(event)
	return call.token, call.err
}

// logsAsError reports whether a failure is logged at error level, once until
// its code changes or an exchange succeeds, rather than as a warning on every
// failure. Terminal failures and a failing token source need an operator to
// change something, such as a trusted workload or a token volume mount.
func logsAsError(err *WorkloadIdentityError) bool {
	return err.Terminal || err.Code == WorkloadSubjectTokenUnavailable
}

// describeWorkloadError formats a failure for the logs with the server's
// details, such as the link that approves a pending request for a trusted
// workload.
func describeWorkloadError(err *WorkloadIdentityError) string {
	if len(err.Details) == 0 {
		return err.Error()
	}
	details, marshalErr := json.Marshal(err.Details)
	if marshalErr != nil {
		return fmt.Sprintf("%s (details: %v)", err.Error(), err.Details)
	}
	return fmt.Sprintf("%s (details: %s)", err.Error(), details)
}

// notifyExchange calls OnExchange. A panic in it is logged and goes no
// further, so a faulty callback cannot stop the definitions poller or crash
// the app.
func (s *workloadTokenSource) notifyExchange(event WorkloadExchangeEvent) {
	if s.onExchange == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			// Log the panic's type, never its value: the value can hold data
			// the callback was handling.
			s.logger.Errorf("[FEATURE FLAGS] WorkloadIdentity.OnExchange panicked (%T); the exchange result is unchanged", r)
		}
	}()
	s.onExchange(event)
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

// retryAfterUnauthorized decides what the definitions request does after
// PostHog refused token with a 401, and reports whether it may send the
// request once more with the token accessToken returns next. It follows the
// spec's steps in order:
//
//  1. The cached token is valid and is not token: retry with it, no exchange.
//  2. An exchange is in flight: drop token if cached, retry after it.
//  3. A 401 started an exchange less than workloadUnauthorizedExchangeInterval
//     ago: no retry, and the cached token stays.
//  4. A failed exchange's retry time has not passed: drop token if cached, no
//     retry.
//  5. Otherwise: drop token if cached, start the window, retry after a new
//     exchange.
//
// Only step 5 starts the window, so a retry that costs no exchange never
// delays the exchange a later 401 needs.
func (s *workloadTokenSource) retryAfterUnauthorized(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()

	if s.token != "" && s.token != token && now.Before(s.expiresAt) {
		return true
	}
	if s.inflight != nil {
		s.dropToken(token)
		return true
	}
	if now.Before(s.unauthorizedAt.Add(workloadUnauthorizedExchangeInterval)) {
		return false
	}

	s.dropToken(token)
	if now.Before(s.retryAt) {
		return false
	}
	s.unauthorizedAt = now
	return true
}

// dropToken forgets token if it is still the cached one. The caller holds mu.
func (s *workloadTokenSource) dropToken(token string) {
	if s.token == token {
		s.token, s.expiresAt, s.refreshAt = "", time.Time{}, time.Time{}
	}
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

// issuedWorkloadToken is a token a successful exchange returned.
type issuedWorkloadToken struct {
	token    string
	lifetime time.Duration
	// sentAt is when the exchange request was sent. The token expires its
	// lifetime after this, never after the response arrived.
	sentAt time.Time
}

// safeExchange runs exchange and turns a panic in it, such as one from a
// custom http.RoundTripper, into a failed exchange, so the callers waiting on
// this exchange are always released and the panic never reaches the app.
func (s *workloadTokenSource) safeExchange(ctx context.Context) (issued issuedWorkloadToken, werr *WorkloadIdentityError) {
	defer func() {
		if r := recover(); r != nil {
			issued = issuedWorkloadToken{}
			werr = &WorkloadIdentityError{Code: WorkloadNetworkError, Message: fmt.Sprintf("the token exchange request panicked (%T)", r)}
		}
	}()
	return s.exchange(ctx)
}

// exchange trades a fresh OIDC token for a PostHog token. One timeout covers
// both the SubjectToken call and the request.
func (s *workloadTokenSource) exchange(ctx context.Context) (issuedWorkloadToken, *WorkloadIdentityError) {
	ctx, cancel := context.WithTimeout(ctx, s.exchangeTimeout)
	defer cancel()

	subjectToken, werr := s.callSubjectToken(ctx)
	if werr != nil {
		return issuedWorkloadToken{}, werr
	}

	form := url.Values{
		"grant_type":         {workloadGrantType},
		"subject_token":      {subjectToken},
		"subject_token_type": {workloadSubjectTokenType},
		"resource":           {s.host + "/api/projects/" + strconv.Itoa(s.projectID)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.host+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return issuedWorkloadToken{}, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), Err: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", SDKName+"/"+getVersion())

	sentAt := s.now()
	res, err := s.http.Do(req)
	if err != nil {
		return issuedWorkloadToken{}, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), Err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxWorkloadResponseBytes))
	if err != nil {
		return issuedWorkloadToken{}, &WorkloadIdentityError{Code: WorkloadNetworkError, Message: err.Error(), StatusCode: res.StatusCode, Err: err}
	}

	if res.StatusCode != http.StatusOK {
		return issuedWorkloadToken{}, exchangeResponseError(res, body, s.now())
	}

	var issued struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &issued); err != nil || issued.AccessToken == "" || issued.ExpiresIn <= 0 {
		return issuedWorkloadToken{}, &WorkloadIdentityError{
			Code:       WorkloadServerError,
			Message:    "the token exchange response has no access_token or positive expires_in",
			StatusCode: res.StatusCode,
			Err:        err,
		}
	}
	return issuedWorkloadToken{
		token:    issued.AccessToken,
		lifetime: time.Duration(issued.ExpiresIn * float64(time.Second)),
		sentAt:   sentAt,
	}, nil
}

// subjectTokenResult is what one SubjectToken call returned.
type subjectTokenResult struct {
	token string
	err   error
	// panicType is the type of the value SubjectToken panicked with, or empty
	// when it returned.
	panicType string
}

// callSubjectToken calls SubjectToken on its own goroutine so that ctx bounds
// the call even when the source ignores ctx, and a panic in the source fails
// the exchange instead of crashing the app. A source that outlives ctx keeps
// running, and no other call starts until it returns.
func (s *workloadTokenSource) callSubjectToken(ctx context.Context) (string, *WorkloadIdentityError) {
	s.mu.Lock()
	if s.subjectTokenRunning {
		s.mu.Unlock()
		return "", &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: "SubjectToken has not returned from its previous call"}
	}
	s.subjectTokenRunning = true
	s.mu.Unlock()

	results := make(chan subjectTokenResult, 1)
	go func() {
		var result subjectTokenResult
		defer func() {
			if r := recover(); r != nil {
				// Keep the panic's type, never its value: the value can hold the
				// subject token.
				result = subjectTokenResult{panicType: fmt.Sprintf("%T", r)}
			}

			s.mu.Lock()
			s.subjectTokenRunning = false
			s.mu.Unlock()

			results <- result
		}()

		result.token, result.err = s.subjectToken(ctx, s.host)
	}()

	select {
	case result := <-results:
		return subjectTokenFromResult(result)
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", &WorkloadIdentityError{
				Code:    WorkloadSubjectTokenUnavailable,
				Message: fmt.Sprintf("SubjectToken did not return within %s", s.exchangeTimeout),
				Err:     ctx.Err(),
			}
		}
		return "", &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: "SubjectToken was canceled", Err: ctx.Err()}
	}
}

func subjectTokenFromResult(result subjectTokenResult) (string, *WorkloadIdentityError) {
	if result.panicType != "" {
		return "", &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: fmt.Sprintf("SubjectToken panicked (%s)", result.panicType)}
	}
	if result.err != nil {
		return "", &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: result.err.Error(), Err: result.err}
	}

	token := strings.TrimSpace(result.token)
	if token == "" {
		return "", &WorkloadIdentityError{Code: WorkloadSubjectTokenUnavailable, Message: "SubjectToken returned an empty token"}
	}
	return token, nil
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
		// A 5xx follows the transient backoff even when it sends Retry-After,
		// so a struggling server cannot pause exchanges for longer than
		// workloadMaxBackoff.
		werr.Code = cmp.Or(werr.Code, WorkloadServerError)
	default:
		werr.Code, werr.Terminal = cmp.Or(werr.Code, WorkloadExchangeRejected), true
	}
	return werr
}
