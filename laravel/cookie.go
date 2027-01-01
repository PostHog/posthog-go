package posthoglaravel

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"go.laravel.com/web"
)

// The optional posthog-js cookie fallback of the tracing-headers spec.

const (
	defaultSessionIdle = 30 * time.Minute
	minSessionIdle     = time.Minute
	maxSessionIdle     = 10 * time.Hour
	maxSessionAge      = 24 * time.Hour
)

type cookieIdentity struct {
	distinctID string
	identified bool
	sessionID  string
}

// readCookie reads the posthog-js cookie of the project with token, unless the
// visitor opted out.
func readCookie(r *web.Request, token string, idle time.Duration, now time.Time) (cookieIdentity, bool) {
	if token == "" {
		return cookieIdentity{}, false
	}
	switch strings.TrimSpace(r.CookieValue("__ph_opt_in_out_" + token)) {
	case "0", "false", "no":
		return cookieIdentity{}, false
	}
	// Laravel already percent-decoded the value.
	return parseCookie(r.CookieValue(cookieName(token)), idle, now)
}

// cookieName replaces the characters of the token that posthog-js replaces.
func cookieName(token string) string {
	return "ph_" + strings.NewReplacer("+", "PL", "/", "SL", "=", "EQ").Replace(token) + "_posthog"
}

func parseCookie(value string, idle time.Duration, now time.Time) (cookieIdentity, bool) {
	var cookie struct {
		DistinctID any             `json:"distinct_id"`
		UserState  any             `json:"$user_state"`
		Session    json.RawMessage `json:"$sesid"`
	}
	if !decodeNumbers([]byte(value), &cookie) {
		return cookieIdentity{}, false
	}
	identity := cookieIdentity{
		identified: cookie.UserState == "identified",
		sessionID:  liveSession(cookie.Session, idle, now),
	}
	switch id := cookie.DistinctID.(type) {
	case string:
		identity.distinctID = strings.TrimSpace(id)
	case json.Number:
		identity.distinctID = id.String()
	}
	return identity, identity.distinctID != ""
}

// liveSession returns the session ID of $sesid, [last activity, session ID,
// start] in milliseconds, when its last activity is within the idle timeout
// and its start is within 24 hours. The two-item form starts at its last
// activity.
func liveSession(raw json.RawMessage, idle time.Duration, now time.Time) string {
	var session []any
	if !decodeNumbers(raw, &session) || len(session) < 2 {
		return ""
	}
	lastActivity, ok := milliseconds(session[0])
	if !ok {
		return ""
	}
	id, _ := session[1].(string)
	started := lastActivity
	if len(session) > 2 {
		if at, ok := milliseconds(session[2]); ok {
			started = at
		}
	}
	idle = min(max(idle, minSessionIdle), maxSessionIdle)
	if !within(now, lastActivity, idle) || !within(now, started, maxSessionAge) {
		return ""
	}
	return strings.TrimSpace(id)
}

func within(now time.Time, at int64, limit time.Duration) bool {
	return at >= now.Add(-limit).UnixMilli() && at <= now.Add(limit).UnixMilli()
}

func milliseconds(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	ms, err := number.Int64()
	return ms, err == nil
}

func decodeNumbers(data []byte, into any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(into) == nil
}
