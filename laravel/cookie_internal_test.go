package posthoglaravel

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/posthog/posthog-go/v2"
)

func TestTheCookieNameReplacesWhatPostHogJSReplaces(t *testing.T) {
	require.Equal(t, "ph_phc_aPLbSLcEQ_posthog", cookieName("phc_a+b/c="))
}

func TestParseCookie(t *testing.T) {
	now := time.UnixMilli(1_000_000_000_000)
	ms := now.UnixMilli()
	minute := time.Minute.Milliseconds()
	for _, test := range []struct {
		name, cookie string
		idle         time.Duration
		want         cookieIdentity
	}{
		{"live", fmt.Sprintf(`{"distinct_id":"u","$user_state":"identified","$sesid":[%d,"s",%d]}`, ms-minute, ms-60*minute), defaultSessionIdle, cookieIdentity{"u", true, "s"}},
		{"idle", fmt.Sprintf(`{"distinct_id":"u","$sesid":[%d,"s",%d]}`, ms-31*minute, ms-31*minute), defaultSessionIdle, cookieIdentity{"u", false, ""}},
		{"over a day old", fmt.Sprintf(`{"distinct_id":"u","$sesid":[%d,"s",%d]}`, ms, ms-25*60*minute), defaultSessionIdle, cookieIdentity{"u", false, ""}},
		{"two items", fmt.Sprintf(`{"distinct_id":"u","$sesid":[%d,"s"]}`, ms), defaultSessionIdle, cookieIdentity{"u", false, "s"}},
		{"clamped timeout", fmt.Sprintf(`{"distinct_id":"u","$sesid":[%d,"s"]}`, ms-minute/2), time.Second, cookieIdentity{"u", false, "s"}},
		{"extreme timestamp", fmt.Sprintf(`{"distinct_id":"u","$sesid":[%d,"s",%d]}`, math.MinInt64, ms), defaultSessionIdle, cookieIdentity{"u", false, ""}},
		{"numeric ID", `{"distinct_id":12345678901234567890}`, defaultSessionIdle, cookieIdentity{"12345678901234567890", false, ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseCookie(test.cookie, test.idle, now)
			require.True(t, ok)
			require.Equal(t, test.want, got)
		})
	}
	for _, malformed := range []string{"", "not json", "{}", `{"distinct_id":""}`, `{"distinct_id":[1]}`} {
		_, ok := parseCookie(malformed, defaultSessionIdle, now)
		require.False(t, ok, malformed)
	}
}

func TestAnErrorThatWrapsItselfEnds(t *testing.T) {
	loop := &loopError{}
	loop.next = loop
	exception := newException(loop, &posthog.ExceptionMechanism{Type: mechanismGeneric}, sourceReportable, "")
	require.Len(t, exception.ExceptionList, 1)
}

type loopError struct{ next error }

func (*loopError) Error() string   { return "" }
func (e *loopError) Unwrap() error { return e.next }
