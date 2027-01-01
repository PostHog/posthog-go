// Package posthoglaravel adds PostHog to [Laravel for Go] applications.
//
// List the package in bootstrap/app.go:
//
//	laravel.Options{
//		Packages: []laravel.Package{posthoglaravel.New()},
//	}
//
// It reads [Config] from POSTHOG_* environment variables, runs every request
// with a PostHog request context, captures the failures Laravel reports as
// $exception events, and flushes queued events when the server or a queue
// worker stops. To identify logged-in users, append [IdentifyUser] to the web
// or API middleware after auth.Session.
//
// Laravel for Go is in 0.x and this package's API is made of its types, so a
// minor release of this module may change that API or require a newer Laravel.
//
// [Laravel for Go]: https://laravel.com/go
package posthoglaravel
