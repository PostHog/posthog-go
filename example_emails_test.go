package posthog_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/posthog/posthog-go/v2"
)

// A template made transactional in PostHog, sent by its ID. The secret key is
// a project secret API key with the transactional_email:write scope.
func ExampleEmails_template() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{
		Endpoint:  "https://eu.i.posthog.com",
		SecretKey: "phs_...",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	result, err := client.Emails().Send(context.Background(), posthog.TemplateEmail{
		To:             "user@example.com",
		TemplateID:     "0190f6d2-7c1e-7b3a-9f5e-1c2d3e4f5a6b",
		TemplateData:   map[string]interface{}{"name": "Ada"},
		DistinctID:     "user_123",
		IdempotencyKey: "welcome:user_123",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("queued", result.ID)
}

// Content your code rendered, named by a key. Render a React email to HTML in
// your app first, for example with @react-email/render, and pass the HTML.
func ExampleEmails_code() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	renderedHTML := "<p>Reset your password: https://example.com/reset/abc</p>"
	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "password-reset",
		Subject:     "Reset your password",
		HTML:        renderedHTML,
		DistinctID:  "user_123",
	})

	var emailErr *posthog.EmailError
	if errors.As(err, &emailErr) && emailErr.Code == "recipient_suppressed" {
		fmt.Println("skipped a suppressed recipient:", emailErr.Fix)
	}
}

// Marketing email in one of the project's message categories, named by its
// key. PostHog skips recipients who opted out, and fills {{ unsubscribe_url }}
// with the recipient's preferences link.
func ExampleEmails_marketing() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "monthly-newsletter",
		Subject:     "What's new this month",
		HTML:        `<p>Our news</p><a href="{{ unsubscribe_url }}">Unsubscribe</a>`,
		Category:    "newsletter",
		DistinctID:  "user_123",
	})

	if err != nil {
		var emailErr *posthog.EmailError
		if errors.As(err, &emailErr) && emailErr.Code == "category_not_found" {
			log.Fatal("create the newsletter category in PostHog first")
		}
		log.Fatal(err)
	}
}

// A receipt with a copy to finance and the PDF attached. Send uploads the PDF
// to PostHog's file storage unless PostHog already has it, then sends the
// email.
func ExampleEmails_attachments() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	receiptPDF, err := os.ReadFile("receipt.pdf")
	if err != nil {
		log.Fatal(err)
	}
	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "receipt",
		Subject:     "Your receipt",
		HTML:        "<p>Thanks for your order. Your receipt is attached.</p>",
		Cc:          []string{"finance@example.com"},
		Attachments: []posthog.EmailAttachment{
			{Filename: "receipt.pdf", Content: receiptPDF, ContentType: "application/pdf"},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}

// Mark an email that carries no login link, reset token or code as not
// sensitive. PostHog then counts its clicks too, as it does for a template
// send that isn't sensitive.
func ExampleEmails_sensitive() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "weekly-digest",
		Subject:     "Your weekly digest",
		HTML:        `<p><a href="https://example.com/blog">Read this week's posts</a></p>`,
		Sensitive:   posthog.Ptr(false),
	})
	if err != nil {
		log.Fatal(err)
	}
}

// Choose what PostHog tracks, whatever the email's sensitivity. This digest
// counts clicks but captures no engagement events for the recipient.
func ExampleEmails_tracking() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "weekly-digest",
		Subject:     "Your weekly digest",
		HTML:        `<p><a href="https://example.com/blog">Read this week's posts</a></p>`,
		Tracking:    posthog.EmailTrackingWith(posthog.EmailTrackingOptions{Clicks: posthog.Ptr(true), Engagement: posthog.Ptr(false)}),
	})
	if err != nil {
		log.Fatal(err)
	}
}

// Thread an email under an order and label its events so you can break them
// down by properties.$email_tags.plan.
func ExampleEmails_headersAndTags() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	_, err = client.Emails().Send(context.Background(), posthog.CodeEmail{
		To:          "user@example.com",
		TemplateKey: "order-shipped",
		Subject:     "Your order shipped",
		HTML:        "<p>On its way</p>",
		Headers:     map[string]string{"X-Entity-Ref-ID": "order-1234"},
		Tags:        map[string]string{"plan": "pro"},
	})
	if err != nil {
		log.Fatal(err)
	}
}

// Read what happened to a sent email, for 30 days after the send.
func ExampleEmails_Get() {
	client, err := posthog.NewWithConfig("phc_...", posthog.Config{SecretKey: "phs_..."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	status, err := client.Emails().Get(context.Background(), "01a18356-c56c-0001-e494-7666bc915188")
	if err != nil {
		log.Fatal(err)
	}
	if status.Status == "bounced" {
		fmt.Println("bounced:", status.Reason)
	}
}
