package posthoglaravel

import (
	"context"
	"errors"
	"flag"
	"strings"
	"time"

	"github.com/google/uuid"
	laravel "go.laravel.com"
	"go.laravel.com/console"

	"github.com/posthog/posthog-go/v2"
)

const testSendTimeout = 30 * time.Second

var (
	_ laravel.Command = (*doctorCommand)(nil)
	_ laravel.Command = (*testCommand)(nil)
)

type doctorCommand struct {
	cfg Config
}

func (*doctorCommand) Name() string { return "posthog:doctor" }
func (*doctorCommand) Description() string {
	return "Check the PostHog configuration, without a network request"
}

func (d *doctorCommand) Run(_ context.Context, c *console.Console) error {
	failed := false
	switch {
	case d.cfg.ProjectToken == "":
		c.Error("POSTHOG_PROJECT_TOKEN isn't set, so PostHog sends nothing.")
		failed = true
	case strings.HasPrefix(d.cfg.ProjectToken, "phx_"):
		c.Error("POSTHOG_PROJECT_TOKEN is a personal API key. Use the project token, which starts with phc_.")
		failed = true
	}
	if host := d.cfg.Host; host != "" && !strings.HasPrefix(host, "https://") && !strings.HasPrefix(host, "http://") {
		c.Error("POSTHOG_HOST must be an HTTP or HTTPS URL.")
		failed = true
	}
	if !d.cfg.Enabled {
		c.Warn("POSTHOG_ENABLED is false, so PostHog sends nothing.")
	}
	if failed {
		return console.Exit(1)
	}
	c.Success("PostHog is configured. No network check was made; run posthog:test --send to send a test event.")
	return nil
}

type testCommand struct {
	send bool
}

func (*testCommand) Name() string        { return "posthog:test" }
func (*testCommand) Description() string { return "Send one test event to PostHog, without user data" }

func (t *testCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&t.send, "send", false, "Allow the event to be sent")
}

func (t *testCommand) Run(ctx context.Context, c *console.Console) error {
	svc := serviceOf(ctx)
	if !t.send {
		c.Error("Pass --send to send a test event to PostHog.")
		return console.Exit(1)
	}
	if !svc.Sends() {
		c.Error("PostHog is disabled or has no project token, so nothing was sent.")
		return console.Exit(1)
	}

	event := posthog.Capture{DistinctId: "posthog-test-" + uuid.NewString(), Event: "posthog test event"}
	var err error
	if svc.Replaced() {
		err = svc.Client().Enqueue(event)
	} else {
		err = sendNow(ctx, svc.Token, svc.Config, event)
	}
	if err != nil {
		c.Errorf("PostHog didn't accept the test event: %v", err)
		return console.Exit(1)
	}
	c.Successf("Sent a posthog test event for %s.", event.DistinctId)
	return nil
}

// sendNow delivers event with a client of its own, whose callback tells
// whether PostHog accepted it.
func sendNow(ctx context.Context, token string, cfg posthog.Config, event posthog.Capture) error {
	outcome := make(delivery, 1)
	cfg.Callback = outcome
	client, err := posthog.NewWithConfig(token, cfg)
	if err != nil {
		return err
	}
	if err := client.Enqueue(event); err != nil {
		_ = client.Close()
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, testSendTimeout)
	defer cancel()
	if err := client.CloseWithContext(ctx); err != nil {
		return err
	}
	select {
	case err := <-outcome:
		return err
	default:
		return errors.New("the event was dropped before it was sent, such as by BeforeSend")
	}
}

type delivery chan error

func (d delivery) Success(posthog.APIMessage)            { d <- nil }
func (d delivery) Failure(_ posthog.APIMessage, e error) { d <- e }
