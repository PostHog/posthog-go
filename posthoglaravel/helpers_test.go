package posthoglaravel_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/posthog/posthog-go/posthoglaravel/v2"
	"github.com/posthog/posthog-go/posthoglaravel/v2/posthoglaraveltest"
	"github.com/posthog/posthog-go/v2"
)

const testToken = "phc_test"

type User struct{ ID string }

func (u User) AuthIdentifier() string    { return u.ID }
func (u User) AuthPassword() string      { return "" }
func (u User) AuthRememberToken() string { return "" }
func (u User) FeatureScope() string      { return feature.KeyOf("User", u.ID) }

// users makes every ID a user, so the tests need no database.
type users struct{}

func (users) Find(_ context.Context, id string) (*User, error)         { return &User{ID: id}, nil }
func (users) FindForLogin(context.Context, string) (*User, error)      { return nil, auth.ErrUserNotFound }
func (users) FindByEmail(context.Context, string) (*User, error)       { return nil, auth.ErrUserNotFound }
func (users) UpdatePassword(context.Context, *User, string) error      { return nil }
func (users) UpdateRememberToken(context.Context, *User, string) error { return nil }

type paymentError struct{ Provider string }

func (e *paymentError) Error() string { return e.Provider + " is down" }

func capture(ctx context.Context, event string) {
	_ = posthoglaravel.From(ctx).Enqueue(posthog.Capture{Event: event})
}

func text(event string) web.Handler {
	return func(r *web.Request) *web.Response {
		capture(r, event)
		return web.Text("ok")
	}
}

type shipOrder struct{ Fail string }

func (j shipOrder) Handle(ctx context.Context) error {
	capture(ctx, "order shipped")
	switch j.Fail {
	case "error":
		return &paymentError{"stripe"}
	case "missing":
		return web.Errorf(http.StatusNotFound, "no such order")
	case "panic":
		panic("the truck is gone")
	}
	return nil
}

func webRoutes(route *routing.Router, _ *config.Config) {
	route.Get("/work", text("work completed"))
	route.Get("/users/{user}", text("profile viewed"))
	route.Get("/login/{id}", func(r *web.Request) *web.Response {
		if err := auth.Login(r, &User{ID: r.PathValue("id")}, false); err != nil {
			return web.Fail(err)
		}
		return web.Text("ok")
	})
	route.Get("/fail/{id}", func(r *web.Request) *web.Response {
		return web.Fail(&paymentError{"stripe"})
	})
	route.Get("/panic", func(*web.Request) *web.Response { panic("the cart is gone") })
	route.Get("/missing", func(*web.Request) *web.Response { return web.Abort(http.StatusNotFound) })
	route.Get("/report", func(r *web.Request) *web.Response {
		r.Report(&paymentError{"search"})
		return web.Text("ok").WithStatus(http.StatusInternalServerError)
	})
	route.Get("/report-then-fail", func(r *web.Request) *web.Response {
		r.Report(&paymentError{"search"})
		return web.Fail(&paymentError{"stripe"})
	})
	route.Get("/slow", func(r *web.Request) *web.Response {
		<-r.Done()
		return web.Text("late")
	}).Timeout(10 * time.Millisecond)
	route.Get("/background", func(r *web.Request) *web.Response {
		r.Background(func(ctx context.Context) error {
			capture(ctx, "background work")
			return &paymentError{"webhooks"}
		})
		return web.Text("ok")
	})
	route.Get("/stream", func(r *web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			capture(r, "streamed")
			_, err := io.WriteString(w, "ok")
			return err
		})
	})
	route.Get("/dispatch", func(r *web.Request) *web.Response {
		if _, err := queue.Dispatch(r, shipOrder{Fail: r.URL.Query().Get("fail")}); err != nil {
			return web.Fail(err)
		}
		return web.Text("ok")
	})
	route.Get("/other-user", func(r *web.Request) *web.Response {
		_ = posthoglaravel.From(r).Enqueue(posthog.Capture{DistinctId: "someone-else", Event: "invited"})
		_ = posthog.EnqueueWithContext(r, posthoglaravel.From(r), posthog.Capture{Event: "inviting"})
		return web.Text("ok")
	})
}

func options(change ...func(*posthoglaravel.Config)) laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{posthoglaravel.New(change...)},
		Users:    []laravel.UserProvider{laravel.Users[User](users{})},
		Jobs:     []any{shipOrder{}},
		Routes: laravel.Routes{
			Web: webRoutes,
			API: func(route *routing.Router, _ *config.Config) {
				route.Get("/orders/{order}", text("order viewed"))
			},
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/hooks/{token}", text("hook received"))
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[User]{}, posthoglaravel.IdentifyUser{})
		},
	}
}

// newApp builds an application whose events the returned fake records.
func newApp(t *testing.T, env map[string]string, change ...func(*posthoglaravel.Config)) (*laraveltest.Client, *posthoglaraveltest.Fake) {
	t.Helper()
	client := laraveltest.New(t, options(change...), withEnv(env))
	return client, posthoglaraveltest.New(t, client)
}

func withEnv(env map[string]string) laraveltest.Option {
	all := map[string]string{"POSTHOG_PROJECT_TOKEN": testToken}
	maps.Copy(all, env)
	return laraveltest.Env(all)
}

func only(t *testing.T, events []posthoglaraveltest.Event) posthoglaraveltest.Event {
	t.Helper()
	require.Len(t, events, 1)
	return events[0]
}

// exceptionOf returns the first entry of an $exception event and its mechanism.
func exceptionOf(t *testing.T, event posthoglaraveltest.Event) (entry, mechanism map[string]any) {
	t.Helper()
	list, _ := event.Properties["$exception_list"].([]any)
	require.NotEmpty(t, list)
	entry = list[0].(map[string]any)
	return entry, entry["mechanism"].(map[string]any)
}

func framesOf(entry map[string]any) []any {
	stacktrace, _ := entry["stacktrace"].(map[string]any)
	frames, _ := stacktrace["frames"].([]any)
	return frames
}

// memoryQueue is a queue connection that keeps payloads until a worker runs.
type memoryQueue struct {
	mu       sync.Mutex
	payloads [][]byte
}

func (q *memoryQueue) Push(_ context.Context, _ string, payload []byte, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.payloads = append(q.payloads, bytes.Clone(payload))
	return nil
}

func (q *memoryQueue) Reserve(context.Context, []string) (queue.Reserved, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.payloads) == 0 {
		return nil, nil
	}
	payload := q.payloads[0]
	q.payloads = q.payloads[1:]
	return memoryJob(payload), nil
}

func (q *memoryQueue) Clear(context.Context, string) (int64, error) { return 0, nil }

type memoryJob []byte

func (memoryJob) Queue() string                                        { return "default" }
func (j memoryJob) Payload() []byte                                    { return j }
func (memoryJob) Attempts() int                                        { return 1 }
func (memoryJob) Renew(context.Context) (bool, error)                  { return true, nil }
func (memoryJob) Delete(context.Context) (bool, error)                 { return true, nil }
func (memoryJob) Release(context.Context, time.Duration) (bool, error) { return true, nil }

func withQueue(jobs *memoryQueue) laraveltest.Option {
	return laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.QueueConnections = map[string]queue.Connection{"memory": {Driver: jobs}}
	})
}

func newQueueApp(t *testing.T, env map[string]string) (*laraveltest.Client, *posthoglaraveltest.Fake, *memoryQueue) {
	t.Helper()
	jobs := &memoryQueue{}
	all := map[string]string{"QUEUE_CONNECTION": "memory"}
	maps.Copy(all, env)
	client := laraveltest.New(t, options(), withEnv(all), withQueue(jobs))
	return client, posthoglaraveltest.New(t, client), jobs
}

func work(client *laraveltest.Client) {
	client.Command("queue:work --stop-when-empty").AssertSuccessful()
}

// fakePostHog is a PostHog server that records what reaches the wire.
type fakePostHog struct {
	*httptest.Server
	mu     sync.Mutex
	events []map[string]any
	flags  []map[string]any
	answer func(body map[string]any) (int, string)
}

func newFakePostHog(t *testing.T) *fakePostHog {
	t.Helper()
	p := &fakePostHog{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readBody(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.URL.Path == "/flags/" || r.URL.Path == "/flags" {
			p.flags = append(p.flags, body)
			status, answer := http.StatusOK, `{"flags":{}}`
			if p.answer != nil {
				status, answer = p.answer(body)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
			return
		}
		results := map[string]any{}
		batch, _ := body["batch"].([]any)
		for _, event := range batch {
			event := event.(map[string]any)
			p.events = append(p.events, event)
			results[event["uuid"].(string)] = map[string]any{"result": "ok"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(p.Close)
	return p
}

func readBody(r *http.Request) (map[string]any, error) {
	reader := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		zipped, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		reader = zipped
	}
	var body map[string]any
	err := json.NewDecoder(reader).Decode(&body)
	return body, err
}

func (p *fakePostHog) named(name string) []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var named []map[string]any
	for _, event := range p.events {
		if event["event"] == name {
			named = append(named, event)
		}
	}
	return named
}

func (p *fakePostHog) evaluations() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]any(nil), p.flags...)
}

var errPlain = errors.New("plain")
