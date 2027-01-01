// Command example is a small Laravel for Go application with PostHog.
//
// Run it from posthoglaravel/example:
//
//	export APP_ENV=local POSTHOG_PROJECT_TOKEN=phc_...
//	export APP_KEY=$(go run . key:generate --show)
//	go run . serve
//
// Then send requests to http://127.0.0.1:8000:
//
//   - GET /work captures an event with the request context.
//   - GET /login/{id} logs in user id. Send its session cookie to later
//     requests to identify them. A real application logs in with a POST.
//   - GET /users/{user} captures an event whose $request_path is /users/{user}.
//   - GET /fail returns a 500 and GET /panic panics. Both are captured as an
//     $exception.
//   - GET /report reports a failure and carries on.
//   - GET /missing returns a 404, which isn't captured.
//   - GET /background captures an event from background work.
//   - GET /flag reads the new-checkout PostHog flag for the logged-in user, with
//     FEATURE_STORE=posthog.
//
// Send X-PostHog-Distinct-Id and X-PostHog-Session-Id to set the request's
// identity and session, as a frontend SDK with tracing headers does. Stop the
// server with Ctrl-C to flush the queued events.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/feature"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/posthoglaravel/v2"
	"github.com/posthog/posthog-go/v2"
)

// User is an ID, so the example needs no database.
type User struct{ ID string }

func (u User) AuthIdentifier() string  { return u.ID }
func (User) AuthPassword() string      { return "" }
func (User) AuthRememberToken() string { return "" }

// FeatureScope evaluates the user's flags for the distinct ID that
// IdentifyUser gives their events.
func (u User) FeatureScope() string { return feature.KeyOf("User", u.ID) }

// Users finds a user for every ID.
type Users struct{}

func (Users) Find(_ context.Context, id string) (*User, error) { return &User{ID: id}, nil }
func (Users) FindForLogin(context.Context, string) (*User, error) {
	return nil, auth.ErrUserNotFound
}
func (Users) FindByEmail(context.Context, string) (*User, error) {
	return nil, auth.ErrUserNotFound
}
func (Users) UpdatePassword(context.Context, *User, string) error      { return nil }
func (Users) UpdateRememberToken(context.Context, *User, string) error { return nil }

var newCheckout = feature.Define("new-checkout", func(context.Context, *User) (bool, error) {
	return false, nil
})

var errPaymentDown = errors.New("the payment provider is down")

func capture(event string) web.Handler {
	return func(r *web.Request) *web.Response {
		_ = posthoglaravel.From(r).Enqueue(posthog.Capture{Event: event})
		return web.Text(event + "\n")
	}
}

func routes(route *routing.Router, _ *config.Config) {
	route.Get("/work", capture("work completed"))
	route.Get("/users/{user}", capture("profile viewed"))
	route.Get("/login/{id}", func(r *web.Request) *web.Response {
		if err := auth.Login(r, &User{ID: r.PathValue("id")}, false); err != nil {
			return web.Fail(err)
		}
		return web.Text("logged in\n")
	})
	route.Get("/fail", func(*web.Request) *web.Response { return web.Fail(errPaymentDown) })
	route.Get("/panic", func(*web.Request) *web.Response { panic("the cart is gone") })
	route.Get("/report", func(r *web.Request) *web.Response {
		r.Report(errPaymentDown)
		return web.Text("reported\n")
	})
	route.Get("/missing", func(*web.Request) *web.Response { return web.Abort(http.StatusNotFound) })
	route.Get("/background", func(r *web.Request) *web.Response {
		r.Background(func(ctx context.Context) error {
			_ = posthoglaravel.From(ctx).Enqueue(posthog.Capture{Event: "background work"})
			return nil
		})
		return web.Text("started\n")
	})
	route.Get("/flag", func(r *web.Request) *web.Response {
		active, err := feature.For(auth.User[User](r)).Active(r, newCheckout)
		if err != nil {
			return web.Fail(err)
		}
		return web.Text(fmt.Sprintf("new-checkout: %t\n", active))
	})
}

func main() {
	laravel.Run(laravel.Options{
		Packages: []laravel.Package{posthoglaravel.New()},
		Users:    []laravel.UserProvider{laravel.Users[User](Users{})},
		Features: []feature.Definition{newCheckout},
		Routes:   laravel.Routes{Web: routes, Health: "/up"},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[User]{}, posthoglaravel.IdentifyUser{})
		},
	})
}
