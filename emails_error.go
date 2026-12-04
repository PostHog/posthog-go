package posthog

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// EmailErrorName is a coarse category of an EmailError, for code that branches
// on the kind of failure rather than the exact code. The names follow Resend's
// error names, so code moved from Resend keeps working.
type EmailErrorName string

const (
	// EmailErrorValidation: PostHog or the client refused the email as sent,
	// such as an unverified sender, a suppressed recipient or an argument the
	// client checks before any request.
	EmailErrorValidation EmailErrorName = "validation_error"
	// EmailErrorMissingAPIKey: the client has no secret key, or PostHog
	// refused it.
	EmailErrorMissingAPIKey EmailErrorName = "missing_api_key"
	// EmailErrorInvalidPermission: the secret key lacks the scope.
	EmailErrorInvalidPermission EmailErrorName = "invalid_permission"
	// EmailErrorNotFound: no template or email with this ID, or the API is not
	// enabled for the project. On Attachments it can also mean this PostHog
	// can't take attachments yet; the client can't tell which.
	EmailErrorNotFound EmailErrorName = "not_found"
	// EmailErrorConcurrentIdempotentRequests: a send with the same idempotency
	// key is still in flight.
	EmailErrorConcurrentIdempotentRequests EmailErrorName = "concurrent_idempotent_requests"
	// EmailErrorInvalidIdempotentRequest: the idempotency key was used with
	// another request.
	EmailErrorInvalidIdempotentRequest EmailErrorName = "invalid_idempotent_request"
	// EmailErrorRateLimitExceeded: PostHog, or file storage for an upload,
	// rate limited the request.
	EmailErrorRateLimitExceeded EmailErrorName = "rate_limit_exceeded"
	// EmailErrorMonthlyQuotaExceeded: the project is over its email quota.
	EmailErrorMonthlyQuotaExceeded EmailErrorName = "monthly_quota_exceeded"
	// EmailErrorDailyQuotaExceeded: the project uploaded as many attachment
	// bytes as it can today, counted in UTC. Files PostHog already has don't
	// count, and emails without new attachments still go out.
	EmailErrorDailyQuotaExceeded EmailErrorName = "daily_quota_exceeded"
	// EmailErrorServiceUnavailable: PostHog, file storage for an upload, or
	// the network was unavailable.
	EmailErrorServiceUnavailable EmailErrorName = "service_unavailable"
	// EmailErrorApplication: anything else.
	EmailErrorApplication EmailErrorName = "application_error"
)

// EmailError reports that PostHog did not queue the email or return its
// status, or that the client could not tell whether it did. Every error that
// Emails returns is an *EmailError; read it with errors.As.
//
// Branch on Code, PostHog's stable error code such as "recipient_suppressed",
// or an SDK code such as "network_error" or "missing_app_host". Name is its
// coarse category. The error never holds the secret key or the request body.
type EmailError struct {
	// Name is the coarse category of the failure (see EmailErrorName).
	Name EmailErrorName
	// Code is PostHog's stable error code or an SDK error code such as "network_error".
	Code string
	// Message is a human-readable summary of the failure.
	Message string
	// StatusCode is the HTTP status when PostHog, or file storage for an
	// upload, answered, and 0 otherwise.
	// A network_error keeps the status of an answer that broke off mid-body.
	StatusCode int
	// Why explains why the request failed, when PostHog provided one.
	Why string
	// Fix suggests how to resolve the error, when PostHog provided one.
	Fix string
	// DocsURL links to documentation for the error, when PostHog provided one.
	DocsURL string
	// Field names the request field the error is about, when there is one.
	Field string
	// RetryAfter is how long PostHog, or file storage for an upload, asked the
	// client to wait before it tries again, and 0 when it did not ask.
	RetryAfter time.Duration
	// MessageID is the message ID of an email PostHog accepted although the
	// call failed, such as a scheduled send whose time PostHog didn't
	// confirm, and empty otherwise.
	MessageID string

	cause error
}

// Error formats the email error code, HTTP status (when present), and message.
func (e *EmailError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("posthog emails: %s (HTTP %d): %s", e.Code, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("posthog emails: %s: %s", e.Code, e.Message)
}

// Unwrap returns the cause, such as a network error, context.DeadlineExceeded,
// ErrSDKDisabled or ErrClosed.
func (e *EmailError) Unwrap() error { return e.cause }

// interruptedBy adds why the wait before a retry ended, such as
// context.DeadlineExceeded, to the last attempt's error.
func (e *EmailError) interruptedBy(cause error) *EmailError {
	e.cause = errors.Join(e.cause, cause)
	return e
}

func newEmailError(code, message string, cause error) *EmailError {
	return &EmailError{Name: emailErrorName(0, code), Code: code, Message: message, cause: cause}
}

// invalidEmail is an argument the client refuses before any request.
func invalidEmail(code, field, message string) *EmailError {
	err := newEmailError(code, message, nil)
	err.Name = EmailErrorValidation
	err.Field = field
	return err
}

// schedulingRequiresCloud refuses a scheduled send to a host that may not
// schedule it: a PostHog from before scheduling would drop ScheduledAt and
// send the email at once, which no check of the answer can undo.
func schedulingRequiresCloud(appHost string) *EmailError {
	err := invalidEmail("scheduling_requires_cloud", "ScheduledAt", "This client sends email to "+originOf(appHost)+", and only PostHog Cloud schedules emails, so "+emailNotSent+".")
	err.Why = "A self-hosted PostHog, or a proxy in front of PostHog Cloud, may send the email at once instead of at ScheduledAt."
	err.Fix = "Send through PostHog Cloud US or EU, or leave out ScheduledAt to send the email now."
	if cloudAppHosts[appHost] == appHost {
		err.Message = "The configured host names " + appHost + " with credentials, a query or a fragment in its URL, and only an exact PostHog Cloud host schedules emails, so " + emailNotSent + "."
		err.Why = "The client schedules only through a host that is exactly PostHog Cloud's."
		err.Fix = "Set Config.AppHost to " + appHost + ", with nothing else in its URL, or leave out ScheduledAt to send the email now."
	}
	// Only a local code that starts with invalid_ is a validation error.
	err.Name = EmailErrorApplication
	return err
}

// originOf is the scheme and host of a URL, so an error never carries
// credentials, a path or a query from Config.AppHost.
func originOf(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return "the configured AppHost"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// scheduleNotConfirmed is an accepted scheduled send whose answer doesn't
// confirm the time asked for, so the email may go out at another time.
func scheduleNotConfirmed(messageID string, status int) *EmailError {
	return &EmailError{
		Name:       EmailErrorApplication,
		Code:       "schedule_not_confirmed",
		Message:    "PostHog accepted the email " + messageID + " without confirming it waits for ScheduledAt, so it may go out now.",
		StatusCode: status,
		Fix:        "Read what happened to the email with Emails.Get(err.MessageID) before you send it again: another send can queue a second email.",
		Field:      "ScheduledAt",
		MessageID:  messageID,
	}
}

func emailErrorName(status int, code string) EmailErrorName {
	if code == "missing_secret_key" || status == http.StatusUnauthorized {
		return EmailErrorMissingAPIKey
	}
	switch status {
	case 0:
		if code == "network_error" {
			return EmailErrorServiceUnavailable
		}
		if strings.HasPrefix(code, "invalid_") {
			return EmailErrorValidation
		}
		return EmailErrorApplication
	case http.StatusBadRequest:
		return EmailErrorValidation
	case http.StatusForbidden:
		return EmailErrorInvalidPermission
	case http.StatusNotFound:
		return EmailErrorNotFound
	case http.StatusConflict:
		if code == "template_outdated" {
			return EmailErrorValidation
		}
		if code == "batch_unavailable" {
			return EmailErrorApplication
		}
		return EmailErrorConcurrentIdempotentRequests
	case http.StatusUnprocessableEntity:
		if code == "idempotency_key_reused" {
			return EmailErrorInvalidIdempotentRequest
		}
		return EmailErrorValidation
	case http.StatusTooManyRequests:
		if code == "quota_limited" {
			return EmailErrorMonthlyQuotaExceeded
		}
		if code == "upload_quota_exceeded" {
			return EmailErrorDailyQuotaExceeded
		}
		return EmailErrorRateLimitExceeded
	case http.StatusServiceUnavailable:
		return EmailErrorServiceUnavailable
	default:
		return EmailErrorApplication
	}
}

// transportFailed is a request the client couldn't finish: no answer, or an
// answer cut off mid-body. PostHog's own answer never counts, even one whose
// code reads "network_error".
func (e *EmailError) transportFailed() bool {
	return e.Code == "network_error" && e.cause != nil
}

// isRetryable says whether waiting can fix the error. A send carries an
// idempotency key, so a retry can't queue a second email. A network_error is
// retryable whatever its status: an answer cut off mid-body can't say what
// PostHog decided, and the retry's full answer does.
func (e *EmailError) isRetryable() bool {
	if e.transportFailed() {
		return true
	}
	if e.Code == "attachment_upload_failed" {
		// File storage throttled, timed out or was down; anything else it
		// refused fails the same way again.
		return e.Name == EmailErrorRateLimitExceeded || e.Name == EmailErrorServiceUnavailable
	}
	switch e.StatusCode {
	case 0:
		return false
	case http.StatusConflict:
		return e.Code == "idempotency_key_in_flight"
	case http.StatusTooManyRequests:
		return e.Code != "quota_limited" && e.Code != "upload_quota_exceeded"
	default:
		return e.StatusCode == http.StatusServiceUnavailable
	}
}
