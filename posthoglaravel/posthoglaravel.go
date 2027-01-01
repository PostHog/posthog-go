package posthoglaravel

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/posthoglaravel/v2/internal/service"
	"github.com/posthog/posthog-go/v2"
)

// Config holds the PostHog settings of an application. [New] reads them from
// the environment, then applies the functions it was given.
type Config struct {
	// ProjectToken is the project token, from POSTHOG_PROJECT_TOKEN. Without
	// one, the client is disabled.
	ProjectToken string
	// Host is the ingestion host, from POSTHOG_HOST. It defaults to US Cloud.
	Host string
	// Enabled reports whether to send anything, from POSTHOG_ENABLED. It
	// defaults to true.
	Enabled bool
	// TracingHeaders reports whether to read the X-PostHog-Distinct-Id and
	// X-PostHog-Session-Id headers, from POSTHOG_TRACING_HEADERS. It defaults
	// to true.
	TracingHeaders bool
	// CookieFallback reports whether to read the identity and session of the
	// posthog-js cookie when a request has neither tracing header, from
	// POSTHOG_COOKIE_FALLBACK. It defaults to false: the server can't see an
	// opt-out that posthog-js keeps in local storage.
	CookieFallback bool
	// SessionIdleTimeout is how long a posthog-js session may be idle before
	// the cookie fallback ignores it, from POSTHOG_SESSION_IDLE_TIMEOUT in
	// seconds. It defaults to 30 minutes, and is clamped to 1 minute through
	// 10 hours.
	SessionIdleTimeout time.Duration
	// CaptureIP reports whether to add the request's $ip, from
	// POSTHOG_CAPTURE_IP. It defaults to true. Behind a proxy, set Laravel's
	// trusted proxies.
	CaptureIP bool
	// CaptureExceptions reports whether to capture the failures Laravel
	// reports, from POSTHOG_CAPTURE_EXCEPTIONS. It defaults to true.
	CaptureExceptions bool
	// CaptureRequests reports whether to capture a laravel_request event for
	// each matched request, from POSTHOG_CAPTURE_REQUESTS. It defaults to
	// false.
	CaptureRequests bool
	// CaptureJobs reports whether to capture a laravel_job event when a queued
	// job finishes, from POSTHOG_CAPTURE_JOBS. It defaults to false.
	CaptureJobs bool

	// Groups returns the groups of a request, such as {"company": "acme"},
	// which every event captured in the request carries. It runs before
	// routing and before the session starts.
	Groups func(r *web.Request) posthog.Groups
	// Client holds any other client settings, such as BeforeSend or SecretKey.
	// Host replaces its Endpoint when set, and Enabled and ProjectToken can
	// disable it.
	Client posthog.Config
}

func configFromEnv(env *config.Env) Config {
	return Config{
		ProjectToken:       env.String("POSTHOG_PROJECT_TOKEN"),
		Host:               env.String("POSTHOG_HOST"),
		Enabled:            env.Bool("POSTHOG_ENABLED", true),
		TracingHeaders:     env.Bool("POSTHOG_TRACING_HEADERS", true),
		CookieFallback:     env.Bool("POSTHOG_COOKIE_FALLBACK", false),
		SessionIdleTimeout: time.Duration(env.Int("POSTHOG_SESSION_IDLE_TIMEOUT", int(defaultSessionIdle/time.Second))) * time.Second,
		CaptureIP:          env.Bool("POSTHOG_CAPTURE_IP", true),
		CaptureExceptions:  env.Bool("POSTHOG_CAPTURE_EXCEPTIONS", true),
		CaptureRequests:    env.Bool("POSTHOG_CAPTURE_REQUESTS", false),
		CaptureJobs:        env.Bool("POSTHOG_CAPTURE_JOBS", false),
	}
}

func (c Config) clientConfig() posthog.Config {
	client := c.Client
	if c.Host != "" {
		client.Endpoint = c.Host
	}
	client.Disabled = client.Disabled || !c.Enabled || c.ProjectToken == ""
	return client
}

// PostHog is the Laravel package. Create it with [New].
type PostHog struct {
	configure []func(cfg *Config)
}

// New returns the package to list in laravel.Options.Packages. Each configure
// function changes the settings read from the environment:
//
//	posthoglaravel.New(func(cfg *posthoglaravel.Config) {
//		cfg.Groups = func(r *web.Request) posthog.Groups {
//			return posthog.NewGroups().Set("company", tenant(r))
//		}
//	})
func New(configure ...func(cfg *Config)) *PostHog {
	return &PostHog{configure: configure}
}

// Register installs the package in an application. Laravel calls it.
func (p *PostHog) Register(app *laravel.Registrar) error {
	cfg := configFromEnv(app.Env())
	for _, change := range p.configure {
		if change != nil {
			change(&cfg)
		}
	}
	client := cfg.clientConfig()
	if err := client.Validate(); err != nil {
		return fmt.Errorf("posthoglaravel: %w", err)
	}

	svc := &service.Service{Token: cfg.ProjectToken, Config: client}
	app.Services(svc)
	app.Middleware(func(m *laravel.Middleware) {
		m.Global.Prepend(requestMiddleware{cfg: cfg})
		// First in each group, so a failure in the group's other middleware
		// already has the route's pattern.
		m.Web.Prepend(routeMiddleware{})
		m.API.Prepend(routeMiddleware{})
	})

	if cfg.CaptureExceptions {
		failures := &exceptionCapture{}
		app.LogHandler(func(next slog.Handler) slog.Handler { return locationHandler{next} })
		app.Errors(web.Errors{Report: failures.report, Respond: failures.respond})
		app.Listeners(laravel.Listen(failures.jobFailed))
	}
	if cfg.CaptureJobs {
		app.Listeners(laravel.Listen(captureJob))
	}

	app.FeatureStore("posthog", featureStore{})
	app.Commands(&doctorCommand{cfg: cfg}, &testCommand{})
	// The client already sends queued events every few seconds. This tick only
	// flushes on shutdown, which Laravel offers on ticks alone, so its interval
	// keeps it from running otherwise.
	app.Ticks(laravel.Tick{
		Name:          "posthog:flush",
		Every:         365 * 24 * time.Hour,
		RunOnShutdown: true,
		Run: func(ctx context.Context) error {
			if client := svc.Built(); client != nil && svc.Sends() {
				return client.FlushWithContext(ctx)
			}
			return nil
		},
	})
	return nil
}

// From returns the application's PostHog client, bound to ctx. Its Enqueue,
// EnqueueAI, and EvaluateFlags methods use the PostHog request context of ctx,
// so a handler doesn't repeat who the event is for:
//
//	_ = posthoglaravel.From(r).Enqueue(posthog.Capture{Event: "checkout completed"})
//
// In a queued job, that is the context of the request that dispatched it.
// Call From where you use the client instead of keeping it across requests.
// Don't close it: the application owns it.
//
// From panics when the application doesn't list the package.
func From(ctx context.Context) posthog.Client {
	return contextClient{Client: serviceOf(ctx).Client(), ctx: ctx}
}

func serviceOf(ctx context.Context) *service.Service {
	return laravel.ServicesOf[*service.Service](ctx)
}
