package posthoglaravel

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/v2"
)

const maxUserAgentLength = 1000

type requestStateKey struct{}

// requestState collects what a request's inner middleware learn, for the
// outermost one, whose own context never sees it.
type requestState struct {
	mu          sync.Mutex
	route       string
	latest      posthog.RequestContext
	anonymousID string
	failures    pendingFailures
}

func stateOf(ctx context.Context) *requestState {
	state, _ := ctx.Value(requestStateKey{}).(*requestState)
	return state
}

func (s *requestState) remember(requestContext posthog.RequestContext, anonymousID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest, s.anonymousID = requestContext, anonymousID
}

// context returns ctx with the identity and route the request ended up with,
// which middleware outside the ones that set them don't have.
func (s *requestState) context(ctx context.Context) context.Context {
	s.mu.Lock()
	latest, anonymous := s.latest, s.anonymousID
	s.mu.Unlock()
	return attach(ctx, latest, anonymous)
}

// requestMiddleware is global middleware that runs each request with a PostHog
// request context. A context that outer code already attached wins over the
// request's headers, except for its URL, path, and IP address.
type requestMiddleware struct {
	cfg Config
}

func (m requestMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	started := time.Now()
	requestContext, anonymous := m.requestContext(r)
	state := &requestState{}
	state.remember(requestContext, anonymous)
	ctx := context.WithValue(attach(r.Context(), requestContext, anonymous), requestStateKey{}, state)
	r = r.WithContext(ctx)
	defer state.failures.close()

	res := next(r)
	if m.cfg.CaptureRequests {
		state.captureRequest(r, res, time.Since(started))
	}
	return res
}

func (m requestMiddleware) requestContext(r *web.Request) (requestContext posthog.RequestContext, anonymousID string) {
	requestContext = posthog.ExtractRequestContext(r.Request, m.cfg.TracingHeaders)
	if userAgent := []rune(strings.TrimSpace(r.UserAgent())); len(userAgent) > 0 {
		requestContext.Properties.Set("$raw_user_agent", string(userAgent[:min(len(userAgent), maxUserAgentLength)]))
	}
	if m.cfg.Groups != nil {
		if groups := m.cfg.Groups(r); len(groups) > 0 {
			requestContext.Properties.Set("$groups", groups)
		}
	}

	if m.cfg.CookieFallback && requestContext.DistinctId == "" && requestContext.SessionId == "" {
		if cookie, ok := readCookie(r, m.cfg.ProjectToken, m.cfg.SessionIdleTimeout, time.Now()); ok {
			requestContext.DistinctId, requestContext.SessionId = cookie.distinctID, cookie.sessionID
			if !cookie.identified {
				anonymousID = cookie.distinctID
				requestContext.Options = posthog.NewOptions().Set(optionPersonProfile, false)
			}
		}
	}

	if outer, ok := posthog.RequestContextFromContext(r); ok {
		if _, set := outer.Options[optionPersonProfile]; set {
			anonymousID = ""
		}
		merged, _ := posthog.RequestContextFromContext(posthog.WithRequestContext(
			posthog.WithFreshRequestContext(context.Background(), requestContext), outer))
		requestContext = merged
	}

	// After the merge, because posthog.NewRequestContextMiddleware around the
	// application sets these too. The raw path may hold a token, so only the
	// route's pattern is sent, and Laravel knows the address behind a proxy.
	for _, key := range []string{"$current_url", "$request_path", "$ip"} {
		delete(requestContext.Properties, key)
	}
	if ip := net.ParseIP(r.IP()); m.cfg.CaptureIP && ip != nil && !ip.IsUnspecified() {
		requestContext.Properties.Set("$ip", ip.String())
	}
	return requestContext, anonymousID
}

// routeMiddleware sets $request_path to the matched route's pattern, such as
// /users/{user}. Routes outside the web and API groups have no $request_path.
type routeMiddleware struct{}

func (routeMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	route := r.Route().URI
	requestContext, ok := posthog.RequestContextFromContext(r)
	if route == "" || !ok {
		return next(r)
	}
	requestContext.Properties = posthog.NewProperties().Merge(requestContext.Properties).Set("$request_path", route)
	if state := stateOf(r); state != nil {
		state.mu.Lock()
		state.route = route
		state.mu.Unlock()
	}
	return next(withRequestContext(r, requestContext, anonymousID(r)))
}

// IdentifyUser is middleware that makes the logged-in user's AuthIdentifier the
// distinct ID of the rest of the request, in place of the tracing header's.
// A guest keeps the identity the request had.
//
// The logged-in user is known only after authentication, so append it after
// auth.Session, or to routes behind another guard:
//
//	m.Web.Append(auth.Session[models.User]{}, posthoglaravel.IdentifyUser{})
type IdentifyUser struct{}

// Handle implements web.Middleware.
func (IdentifyUser) Handle(r *web.Request, next web.Next) *web.Response {
	id := strings.TrimSpace(auth.ID(r))
	if id == "" {
		return next(r)
	}
	requestContext, _ := posthog.RequestContextFromContext(r)
	requestContext.DistinctId = id
	if anonymousID(r) != "" {
		delete(requestContext.Options, optionPersonProfile)
	}
	return next(withRequestContext(r, requestContext, ""))
}

func withRequestContext(r *web.Request, requestContext posthog.RequestContext, anonymousID string) *web.Request {
	if state := stateOf(r); state != nil {
		state.remember(requestContext, anonymousID)
	}
	return r.WithContext(attach(r.Context(), requestContext, anonymousID))
}

var (
	_ web.Middleware  = IdentifyUser{}
	_ laravel.Package = (*PostHog)(nil)
)
