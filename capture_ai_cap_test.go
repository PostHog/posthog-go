package posthog

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

const capHeader = "PostHog-Max-Event-Bytes"

var aiContentKeys = []string{"$ai_input", "$ai_output", "$ai_output_choices", "$ai_input_state", "$ai_output_state", "$ai_tools"}

type sentAIEvent struct {
	Uuid       string                     `json:"uuid"`
	Properties map[string]json.RawMessage `json:"properties"`
}

type aiResponse struct {
	status int
	header string
	body   string
}

// scriptedAIServer records every AI request and answers each through respond,
// which gets the zero-based request number and the uuids in the request. A zero
// status answers 200 with every event ok.
type scriptedAIServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests [][]sentAIEvent
}

func newScriptedAIServer(t *testing.T, respond func(n int, ids []string) aiResponse) *scriptedAIServer {
	t.Helper()
	s := &scriptedAIServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := decodeCaptureBody(t, r.Header.Get("Content-Encoding"), raw)
		var parsed struct {
			Batch []sentAIEvent `json:"batch"`
		}
		require.NoError(t, json.Unmarshal(body, &parsed))
		ids := make([]string, len(parsed.Batch))
		for i, e := range parsed.Batch {
			ids[i] = e.Uuid
		}
		s.mu.Lock()
		n := len(s.requests)
		s.requests = append(s.requests, parsed.Batch)
		s.mu.Unlock()

		var res aiResponse
		if respond != nil {
			res = respond(n, ids)
		}
		if res.header != "" {
			w.Header().Set(capHeader, res.header)
		}
		if res.status == 0 {
			res.status = http.StatusOK
		}
		w.WriteHeader(res.status)
		switch {
		case res.body != "":
			_, _ = w.Write([]byte(res.body))
		case res.status == http.StatusOK:
			_, _ = w.Write([]byte(allOkResultsBody(body)))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *scriptedAIServer) sent() [][]sentAIEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]sentAIEvent(nil), s.requests...)
}

func (s *scriptedAIServer) sends(uuid string) (n int) {
	for _, req := range s.sent() {
		for _, e := range req {
			if e.Uuid == uuid {
				n++
			}
		}
	}
	return n
}

func (s *scriptedAIServer) last() sentAIEvent {
	reqs := s.sent()
	batch := reqs[len(reqs)-1]
	return batch[len(batch)-1]
}

func (e sentAIEvent) hasContent() bool {
	for _, k := range aiContentKeys {
		if _, ok := e.Properties[k]; ok {
			return true
		}
	}
	return false
}

func (e sentAIEvent) stringProp(t *testing.T, key string) string {
	t.Helper()
	var v string
	require.NoError(t, json.Unmarshal(e.Properties[key], &v))
	return v
}

type capOutcome struct {
	mu        sync.Mutex
	successes int
	failures  []error
}

func (o *capOutcome) Success(APIMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.successes++
}

func (o *capOutcome) Failure(_ APIMessage, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failures = append(o.failures, err)
}

func (o *capOutcome) counts() (int, []error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.successes, append([]error(nil), o.failures...)
}

type warnLines struct {
	mu     sync.Mutex
	lines  []string
	errors []string
}

func (l *warnLines) Debugf(string, ...interface{}) {}
func (l *warnLines) Logf(string, ...interface{})   {}
func (l *warnLines) Errorf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprintf(format, args...))
}

func (l *warnLines) errorSnapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.errors...)
}
func (l *warnLines) Warnf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *warnLines) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func capTestClient(t *testing.T, url string, configure func(*Config)) (Client, *capOutcome) {
	t.Helper()
	out := &capOutcome{}
	c := aiTestClient(t, url, func(cfg *Config) {
		cfg.Callback = out
		cfg.RetryAfter = func(int) time.Duration { return time.Millisecond }
		if configure != nil {
			configure(cfg)
		}
	})
	return c, out
}

// aiEvent builds an event of about size bytes whose bulk is either AI content,
// which size handling can remove, or an unrelated property, which it cannot.
func aiEvent(uuid string, size int, withContent bool) Capture {
	bulk := strings.Repeat("x", size)
	props := NewProperties().Set("$ai_model", "test-model")
	if withContent {
		props = props.Set("$ai_input", bulk).Set("$ai_output_choices", []string{"reply"})
	} else {
		props = props.Set("blob", bulk)
	}
	return Capture{Uuid: uuid, DistinctId: "d", Event: "$ai_generation", Properties: props}
}

const (
	capUuidA = "0197a000-0000-7000-8000-00000000000a"
	capUuidB = "0197a000-0000-7000-8000-00000000000b"
)

// sendAndWait enqueues events one at a time, flushing after each so a
// response is learned from before the next event is sized.
func sendAndWait(t *testing.T, c Client, events ...Capture) {
	t.Helper()
	for _, e := range events {
		require.NoError(t, c.EnqueueAI(e))
		require.NoError(t, c.Flush())
	}
}

func TestLearnedCapRaisesTheLimit(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{header: "13000000"}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent(capUuidB, 12_500_000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidB))
	require.True(t, srv.last().hasContent(), "the event fits the learned cap and keeps its content")
	_, failures := out.counts()
	require.Empty(t, failures)
}

func TestLearnedCapLowersTheLimit(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{header: "5000000"}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent(capUuidB, 6_000_000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidB))
	sent := srv.last()
	require.False(t, sent.hasContent(), "an event over the learned cap is stripped before sending")
	require.Equal(t, "event_too_large", sent.stringProp(t, "$ai_content_removal_reason"))
	require.Equal(t, "test-model", sent.stringProp(t, "$ai_model"), "only content properties are removed")
	_, failures := out.counts()
	require.Empty(t, failures)
}

func TestHeaderOnAnErrorStatusStillTeachesTheCap(t *testing.T) {
	for _, status := range []int{400, 402, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
				if n == 0 {
					return aiResponse{status: status, header: "5000000"}
				}
				return aiResponse{}
			})
			c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = Ptr(0) })

			sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent(capUuidB, 6_000_000, true))
			require.NoError(t, c.Close())

			require.False(t, srv.last().hasContent(), "the cap from the error response applies to the next event")
			_, failures := out.counts()
			require.Len(t, failures, 1, "the error itself is reported as before")
			var reqErr *CaptureRequestError
			require.ErrorAs(t, failures[0], &reqErr)
			require.Equal(t, status, reqErr.StatusCode)
		})
	}
}

func TestMalformedCapHeaderIsIgnored(t *testing.T) {
	for _, value := range []string{"12MB", "-1", "0", "48000001", "1e7", "999999"} {
		t.Run(value, func(t *testing.T) {
			srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
				if n == 0 {
					return aiResponse{header: "5000000"}
				}
				return aiResponse{header: value}
			})
			c, _ := capTestClient(t, srv.URL, nil)

			sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent("0197a000-0000-7000-8000-0000000000aa", 100, false), aiEvent(capUuidB, 6_000_000, true))
			require.NoError(t, c.Close())

			require.False(t, srv.last().hasContent(), "the earlier learned 5000000 must stay in force")
		})
	}
}

func TestMissingCapHeaderKeepsTheLastValue(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		if n == 0 {
			return aiResponse{header: "5000000"}
		}
		return aiResponse{}
	})
	c, _ := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent("0197a000-0000-7000-8000-0000000000aa", 100, false), aiEvent(capUuidB, 6_000_000, true))
	require.NoError(t, c.Close())

	require.False(t, srv.last().hasContent())
}

func TestOptionBelowLearnedCapWins(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{header: "12000000"}
	})
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) { cfg.CaptureAIMaxEventBytes = 2_000_000 })

	sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent(capUuidB, 3_000_000, true))
	require.NoError(t, c.Close())

	require.False(t, srv.last().hasContent())
}

func TestOptionAboveTheStartingCapIsUsedUntilCaptureStatesItsCap(t *testing.T) {
	logs := &warnLines{}
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{header: "12000000"}
	})
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) {
		cfg.CaptureAIMaxEventBytes = 30_000_000
		cfg.Logger = logs
	})

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 20_000_000, true)))
	require.NoError(t, c.Flush())
	require.True(t, srv.last().hasContent(), "before learning, the option is the limit")

	sendAndWait(t, c, aiEvent(capUuidB, 13_000_000, true), aiEvent("0197a000-0000-7000-8000-0000000000aa", 13_000_000, true))
	require.NoError(t, c.Close())

	require.False(t, srv.last().hasContent(), "after learning 12000000, the limit is 12000000")
	var capWarnings []string
	for _, line := range logs.snapshot() {
		if strings.Contains(line, "CaptureAIMaxEventBytes") {
			capWarnings = append(capWarnings, line)
		}
	}
	require.Len(t, capWarnings, 1)
	require.Contains(t, capWarnings[0], "30000000")
	require.Contains(t, capWarnings[0], "12000000")
}

func TestQueuedEventIsSizedAgainstANewlyLearnedCap(t *testing.T) {
	release := make(chan struct{})
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		if n == 0 {
			<-release
			return aiResponse{header: "5000000"}
		}
		return aiResponse{}
	})
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) { cfg.Interval = time.Hour; cfg.BatchSize = 10 })

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, false)))
	flushed := make(chan error, 1)
	go func() { flushed <- c.Flush() }()
	require.Eventually(t, func() bool { return len(srv.sent()) == 1 }, 5*time.Second, time.Millisecond)

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 6_000_000, true)))
	close(release)
	require.NoError(t, <-flushed)
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidB))
	require.False(t, srv.last().hasContent(), "the event waiting in the queue meets the cap learned meanwhile")
}

func tooBigBody(uuid string, limit, size int) string {
	return fmt.Sprintf(`{"results":{%q:{"result":"drop","details":"ai_event_too_big","limit":%d,"size":%d}}}`, uuid, limit, size)
}

func TestSizeRefusalStripsAndResendsOnce(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	resent := srv.last()
	require.False(t, resent.hasContent())
	require.Equal(t, "test-model", resent.stringProp(t, "$ai_model"), "only content properties are removed")
	require.Equal(t, "event_too_large", resent.stringProp(t, "$ai_content_removal_reason"))
	var before int
	require.NoError(t, json.Unmarshal(resent.Properties["$ai_event_bytes_before_removal"], &before))
	require.Greater(t, before, 1000)
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures, "a stripped resend is a delivery, not an error")
}

func TestSizeRefusalLimitUpdatesTheLearnedCap(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		}
		return aiResponse{}
	})
	c, _ := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true), aiEvent(capUuidB, 6_000_000, true))
	require.NoError(t, c.Close())

	require.False(t, srv.last().hasContent())
}

func TestStrippedResendRefusedAgainIsDropped(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	successes, failures := out.counts()
	require.Zero(t, successes)
	require.Len(t, failures, 1)
	var eventErr *CaptureEventError
	require.ErrorAs(t, failures[0], &eventErr)
	require.Equal(t, "ai_event_too_big", eventErr.Details)
}

func TestSizeRefusalWithoutContentIsDropped(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, false))
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidA))
	_, failures := out.counts()
	require.Len(t, failures, 1)
}

func TestSingleEventRequestRefusedWith413IsStrippedAndResentOnce(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		if n == 0 {
			return aiResponse{status: http.StatusRequestEntityTooLarge, body: `{"error":"too_large"}`}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	require.False(t, srv.last().hasContent())
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures)
}

func TestBareOrRepeated413TeachesNoCapAndStopsAfterOneResend(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{status: http.StatusRequestEntityTooLarge}
	})
	c, out := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	_, failures := out.counts()
	require.Len(t, failures, 1)
}

func TestMultiEventRequestRefusedWith413IsUnchanged(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{status: http.StatusRequestEntityTooLarge}
	})
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.BatchSize = 2 })

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, true)))
	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 100, true)))
	require.NoError(t, c.Close())

	require.Len(t, srv.sent(), 1)
	_, failures := out.counts()
	require.Len(t, failures, 2)
}

func TestSizeResendHappensWithRetriesDisabled(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = Ptr(0) })

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures)
}

func TestSizeResendRidesAlongsideRetryEvents(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"},%q:{"result":"drop","details":"ai_event_too_big","limit":5000000,"size":6000000}}}`, ids[0], ids[1])}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.BatchSize = 2 })

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, false)))
	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 100, true)))
	require.Eventually(t, func() bool { return len(srv.sent()) == 2 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	require.Equal(t, 2, srv.sends(capUuidB))
	successes, failures := out.counts()
	require.Equal(t, 2, successes)
	require.Empty(t, failures)
}

func TestSizeResendHappensWhenTheAttemptBudgetIsSpent(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		switch n {
		case 0:
			return aiResponse{status: http.StatusServiceUnavailable}
		case 1:
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = Ptr(1) })

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.Eventually(t, func() bool { return srv.sends(capUuidA) == 3 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())

	require.Equal(t, 3, srv.sends(capUuidA))
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures)
}

// backoffWaits records the retry number of every backoff wait.
type backoffWaits struct {
	mu    sync.Mutex
	waits []int
}

func (b *backoffWaits) retryAfter(n int) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.waits = append(b.waits, n)
	return time.Millisecond
}

func (b *backoffWaits) snapshot() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.waits...)
}

func TestSizeResendSpendsNoRetryAndWaitsForNoBackoff(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		switch n {
		case 0:
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		case 1:
			return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"}}}`, ids[0])}
		}
		return aiResponse{}
	})
	waits := &backoffWaits{}
	c, out := capTestClient(t, srv.URL, func(cfg *Config) {
		cfg.MaxRetries = Ptr(1)
		cfg.RetryAfter = waits.retryAfter
	})

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.Eventually(t, func() bool { return srv.sends(capUuidA) == 3 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())

	require.Equal(t, []int{0}, waits.snapshot(), "only the retry waits, and for the first backoff")
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures)
}

func TestSizeResendWithRetryEventsSpendsTheirRetryAndWait(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"},%q:{"result":"drop","details":"ai_event_too_big","limit":5000000,"size":6000000}}}`, ids[0], ids[1])}
		}
		return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"},%q:{"result":"ok"}}}`, ids[0], ids[1])}
	})
	waits := &backoffWaits{}
	c, out := capTestClient(t, srv.URL, func(cfg *Config) {
		cfg.BatchSize = 2
		cfg.MaxRetries = Ptr(1)
		cfg.RetryAfter = waits.retryAfter
	})

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, false)))
	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 100, true)))
	require.Eventually(t, func() bool { return len(srv.sent()) == 2 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())

	require.Len(t, srv.sent(), 2)
	require.Equal(t, []int{0}, waits.snapshot())
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Len(t, failures, 1)
	var eventErr *CaptureEventError
	require.ErrorAs(t, failures[0], &eventErr)
	require.Equal(t, capUuidA, eventErr.EventUUID)
	require.True(t, eventErr.Exhausted)
}

func TestSizeRefusalStillOverTheLimitWithoutContentIsNotResent(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		return aiResponse{body: tooBigBody(ids[0], 1_000_000, 2_100_000)}
	})
	c, out := capTestClient(t, srv.URL, nil)

	props := NewProperties().Set("$ai_input", strings.Repeat("x", 1000)).Set("blob", strings.Repeat("y", 2_000_000))
	sendAndWait(t, c, Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: props})
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidA))
	successes, failures := out.counts()
	require.Zero(t, successes)
	require.Len(t, failures, 1)
	var eventErr *CaptureEventError
	require.ErrorAs(t, failures[0], &eventErr)
	require.Equal(t, "ai_event_too_big", eventErr.Details)
}

func TestMalformedSizeRefusalLimitIsIgnoredWithoutFailingTheResponse(t *testing.T) {
	for _, limit := range []string{`"12MB"`, `1e7`, `-5`} {
		t.Run(limit, func(t *testing.T) {
			srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
				if n == 0 {
					return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"drop","details":"ai_event_too_big","limit":%s},%q:{"result":"ok"}}}`, ids[0], limit, ids[1])}
				}
				return aiResponse{}
			})
			c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.BatchSize = 2 })

			require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 1000, true)))
			require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 100, false)))
			require.Eventually(t, func() bool { return len(srv.sent()) == 2 }, 5*time.Second, time.Millisecond)
			require.NoError(t, c.Close())

			require.False(t, srv.last().hasContent())
			successes, failures := out.counts()
			require.Equal(t, 2, successes)
			require.Empty(t, failures)
		})
	}
}

func TestStrippedEventsCountTowardTheBatchAtTheirFullSize(t *testing.T) {
	srv := newScriptedAIServer(t, nil)
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) { cfg.BatchSize = 10 })

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 13_000_000, true)))
	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 13_000_000, true)))
	require.NoError(t, c.Close())

	reqs := srv.sent()
	require.Len(t, reqs, 2, "each stripped event still holds its content until its callback, so it ships alone")
	for _, req := range reqs {
		require.Len(t, req, 1)
		require.False(t, req[0].hasContent())
	}
}

func TestCaptureAIMaxEventBytesIsValidated(t *testing.T) {
	for _, value := range []int{-1, 48_000_001} {
		cfg := Config{CaptureAIMaxEventBytes: value}
		require.Error(t, cfg.Validate(), "value %d", value)
	}
	for _, value := range []int{0, 1, 48_000_000} {
		cfg := Config{CaptureAIMaxEventBytes: value}
		require.NoError(t, cfg.Validate(), "value %d", value)
	}
}

func TestEventLimitWhenOptionEqualsLearnedCap(t *testing.T) {
	for _, value := range []int{5_000_000, 20_000_000} {
		l := newLane(laneConfig{learnsEventCap: true, eventCapOption: value, maxQueueSize: 1}, 1, nil)
		l.learnedCap.Store(int64(value))
		require.Equal(t, value+aiEnvelopeHeadroom, l.eventLimit(), "option and learned cap both %d", value)
	}
}

func TestEventStillOverTheLimitAfterStrippingIsRefusedLocally(t *testing.T) {
	srv := newScriptedAIServer(t, nil)
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.CaptureAIMaxEventBytes = 1000 })

	event := aiEvent(capUuidA, 100, true).Properties.Set("blob", strings.Repeat("x", 200_000))
	require.NoError(t, c.EnqueueAI(Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: event}))
	require.NoError(t, c.Close())

	require.Empty(t, srv.sent(), "an event that cannot fit is not sent")
	_, failures := out.counts()
	require.Len(t, failures, 1)
	require.ErrorIs(t, failures[0], ErrMessageTooBig)
}

func TestSizeRefusalLimitBelowTheFloorIsNotLearned(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: tooBigBody(ids[0], 999_999, 6_000_000)}
		}
		return aiResponse{}
	})
	c, _ := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true), aiEvent(capUuidB, 6_000_000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA), "the refusal itself is still answered with a stripped resend")
	require.True(t, srv.last().hasContent(), "the starting cap stays in force")
}

func TestContentRemovedWarningsNameOnlyTheEventsSentWithoutContent(t *testing.T) {
	t.Run("an intact batch before a stripped event logs nothing", func(t *testing.T) {
		logs := &warnLines{}
		srv := newScriptedAIServer(t, nil)
		c, _ := capTestClient(t, srv.URL, func(cfg *Config) {
			cfg.BatchSize = 10
			cfg.Interval = time.Hour
			cfg.Logger = logs
		})

		require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, true)))
		require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 13_000_000, true)))

		require.Eventually(t, func() bool { return len(srv.sent()) == 1 }, 5*time.Second, time.Millisecond)
		require.Equal(t, capUuidA, srv.sent()[0][0].Uuid)
		require.True(t, srv.sent()[0][0].hasContent())
		earlyLogs := logs.snapshot()
		require.NoError(t, c.Close())

		require.Empty(t, earlyLogs)
		require.Len(t, logs.snapshot(), 1, "the stripped event is named when its own batch is sent")
	})

	t.Run("each stripped event gets its own line", func(t *testing.T) {
		logs := &warnLines{}
		srv := newScriptedAIServer(t, nil)
		c, _ := capTestClient(t, srv.URL, func(cfg *Config) {
			cfg.BatchSize = 10
			cfg.Interval = time.Hour
			cfg.Logger = logs
		})

		require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 13_000_000, true)))
		require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 13_000_000, true)))
		require.NoError(t, c.Close())

		require.Len(t, srv.sent(), 2)
		require.Len(t, logs.snapshot(), 2)
	})

	t.Run("a stripped event dropped before sending logs nothing", func(t *testing.T) {
		release := make(chan struct{})
		srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
			if n == 0 {
				<-release
				return aiResponse{header: "1000000"}
			}
			return aiResponse{}
		})
		logs := &warnLines{}
		c, out := capTestClient(t, srv.URL, func(cfg *Config) {
			cfg.BatchSize = 10
			cfg.Interval = time.Hour
			cfg.Logger = logs
		})

		require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, false)))
		flushed := make(chan error, 1)
		go func() { flushed <- c.Flush() }()
		require.Eventually(t, func() bool { return len(srv.sent()) == 1 }, 5*time.Second, time.Millisecond)

		props := NewProperties().
			Set("$ai_input", strings.Repeat("x", 11_000_000)).
			Set("blob", strings.Repeat("y", 2_000_000))
		require.NoError(t, c.EnqueueAI(Capture{Uuid: capUuidB, DistinctId: "d", Event: "$ai_generation", Properties: props}))
		time.Sleep(100 * time.Millisecond)
		close(release)
		require.NoError(t, <-flushed)
		require.NoError(t, c.Close())

		require.Equal(t, 0, srv.sends(capUuidB))
		_, failures := out.counts()
		require.Len(t, failures, 1)
		require.ErrorIs(t, failures[0], ErrMessageTooBig)
		require.Empty(t, logs.snapshot())
	})
}

func TestContentRemovedWarningNamesTheEventSizesAndLimit(t *testing.T) {
	logs := &warnLines{}
	srv := newScriptedAIServer(t, nil)
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) {
		cfg.CaptureAIMaxEventBytes = 100_000
		cfg.Logger = logs
	})

	props := NewProperties().
		Set("$ai_model", "test-model").
		Set("$ai_input", "SECRET-CONTENT-"+strings.Repeat("x", 200_000))
	require.NoError(t, c.EnqueueAI(Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: props}))
	require.NoError(t, c.Close())

	lines := logs.snapshot()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "$ai_generation")
	require.Contains(t, lines[0], fmt.Sprint(100_000+aiEnvelopeHeadroom))
	require.Regexp(t, `\(2\d{5} bytes\).*\(\d{2,4} bytes\)`, lines[0], "sizes before and after removal")
	require.NotContains(t, lines[0], "SECRET-CONTENT")
}

func TestSizeResendWarningNamesTheEventSizesAndLimit(t *testing.T) {
	cases := []struct {
		name      string
		response  func(ids []string) aiResponse
		wantLimit string
	}{
		{"ai_event_too_big", func(ids []string) aiResponse {
			return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
		}, "5000000 bytes"},
		{"bare 413", func([]string) aiResponse {
			return aiResponse{status: http.StatusRequestEntityTooLarge}
		}, "not reported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &warnLines{}
			srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
				if n == 0 {
					return tc.response(ids)
				}
				return aiResponse{}
			})
			c, _ := capTestClient(t, srv.URL, func(cfg *Config) { cfg.Logger = logs })

			props := NewProperties().Set("$ai_input", "SECRET-CONTENT-"+strings.Repeat("x", 1000))
			sendAndWait(t, c, Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: props})
			require.NoError(t, c.Close())

			lines := logs.snapshot()
			require.Len(t, lines, 1)
			require.Contains(t, lines[0], "$ai_generation")
			require.Contains(t, lines[0], tc.wantLimit)
			require.Regexp(t, `\(1\d{3} bytes\).*\(\d{2,3} bytes\)`, lines[0], "sizes before and after removal")
			require.NotContains(t, lines[0], "SECRET-CONTENT")
		})
	}
}

func TestSizeResendOnTheLastAttemptLeavesItsRetryEventsExhausted(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
		if n == 0 {
			return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"},%q:{"result":"drop","details":"ai_event_too_big","limit":5000000,"size":6000000}}}`, ids[0], ids[1])}
		}
		return aiResponse{}
	})
	waits := &backoffWaits{}
	c, out := capTestClient(t, srv.URL, func(cfg *Config) {
		cfg.BatchSize = 2
		cfg.MaxRetries = Ptr(0)
		cfg.RetryAfter = waits.retryAfter
	})

	require.NoError(t, c.EnqueueAI(aiEvent(capUuidA, 100, false)))
	require.NoError(t, c.EnqueueAI(aiEvent(capUuidB, 100, true)))
	require.Eventually(t, func() bool { return len(srv.sent()) == 2 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())

	reqs := srv.sent()
	require.Len(t, reqs, 2)
	require.Len(t, reqs[1], 1)
	require.Equal(t, capUuidB, reqs[1][0].Uuid)
	require.False(t, reqs[1][0].hasContent())
	require.Empty(t, waits.snapshot(), "the size resend waits for no backoff")
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Len(t, failures, 1)
	var eventErr *CaptureEventError
	require.ErrorAs(t, failures[0], &eventErr)
	require.Equal(t, capUuidA, eventErr.EventUUID)
	require.True(t, eventErr.Exhausted)
}

func TestAnalyticsLaneNeverRemovesAIContent(t *testing.T) {
	withContent := func(uuid string) Capture {
		return Capture{Uuid: uuid, DistinctId: "d", Event: "$ai_generation", Properties: NewProperties().Set("$ai_input", strings.Repeat("x", 5000))}
	}

	t.Run("over the per-event limit", func(t *testing.T) {
		srv := newScriptedAIServer(t, nil)
		c, out := capTestClient(t, srv.URL, func(cfg *Config) {
			cfg.MaxEventBytes = 2000
			cfg.MaxBatchBytes = 2000
		})

		require.NoError(t, c.Enqueue(withContent(capUuidA)))
		require.NoError(t, c.Close())

		require.Empty(t, srv.sent())
		_, failures := out.counts()
		require.Len(t, failures, 1)
		require.ErrorIs(t, failures[0], ErrMessageTooBig)
	})

	t.Run("refused for size", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			response func(ids []string) aiResponse
		}{
			{"ai_event_too_big", func(ids []string) aiResponse {
				return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
			}},
			{"413", func([]string) aiResponse { return aiResponse{status: http.StatusRequestEntityTooLarge} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
					if n == 0 {
						return tc.response(ids)
					}
					return aiResponse{}
				})
				c, out := capTestClient(t, srv.URL, nil)

				require.NoError(t, c.Enqueue(withContent(capUuidA)))
				require.NoError(t, c.Close())

				require.Equal(t, 1, srv.sends(capUuidA))
				require.True(t, srv.last().hasContent())
				_, failures := out.counts()
				require.Len(t, failures, 1)
			})
		}
	})
}

func TestStrippingRemovesEveryContentKeyAndOverwritesCallerMarkers(t *testing.T) {
	srv := newScriptedAIServer(t, nil)
	c, _ := capTestClient(t, srv.URL, func(cfg *Config) { cfg.CaptureAIMaxEventBytes = 100_000 })

	props := NewProperties().
		Set("$ai_model", "test-model").
		Set("$ai_content_removal_reason", "caller").
		Set("$ai_event_bytes_before_removal", 1)
	for _, key := range aiContentKeys {
		props = props.Set(key, strings.Repeat("x", 50_000))
	}
	require.NoError(t, c.EnqueueAI(Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: props}))
	require.NoError(t, c.Close())

	sent := srv.last()
	for _, key := range aiContentKeys {
		require.NotContains(t, sent.Properties, key)
	}
	require.Equal(t, "test-model", sent.stringProp(t, "$ai_model"))
	require.Equal(t, "event_too_large", sent.stringProp(t, "$ai_content_removal_reason"))
	var before int
	require.NoError(t, json.Unmarshal(sent.Properties["$ai_event_bytes_before_removal"], &before))
	require.Greater(t, before, 6*50_000)
}

func TestBare413KeepsTheLearnedCap(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		switch n {
		case 0:
			return aiResponse{header: "5000000"}
		case 1:
			return aiResponse{status: http.StatusRequestEntityTooLarge}
		}
		return aiResponse{}
	})
	c, _ := capTestClient(t, srv.URL, nil)

	sendAndWait(t, c, aiEvent(capUuidA, 100, false), aiEvent(capUuidB, 1000, true), aiEvent("0197a000-0000-7000-8000-0000000000aa", 6_000_000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidB))
	require.False(t, srv.last().hasContent(), "the 5000000 learned before the bare 413 stays in force")
}

func TestSingleEvent413IsResentWithRetriesDisabled(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		if n == 0 {
			return aiResponse{status: http.StatusRequestEntityTooLarge}
		}
		return aiResponse{}
	})
	c, out := capTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = Ptr(0) })

	sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
	require.NoError(t, c.Close())

	require.Equal(t, 2, srv.sends(capUuidA))
	require.False(t, srv.last().hasContent())
	successes, failures := out.counts()
	require.Equal(t, 1, successes)
	require.Empty(t, failures)
}

func TestSingleEvent413StillOverTheStatedCapWithoutContentIsNotResent(t *testing.T) {
	srv := newScriptedAIServer(t, func(n int, _ []string) aiResponse {
		return aiResponse{status: http.StatusRequestEntityTooLarge, header: "1000000"}
	})
	c, out := capTestClient(t, srv.URL, nil)

	props := NewProperties().Set("$ai_input", strings.Repeat("x", 1000)).Set("blob", strings.Repeat("y", 2_000_000))
	sendAndWait(t, c, Capture{Uuid: capUuidA, DistinctId: "d", Event: "$ai_generation", Properties: props})
	require.NoError(t, c.Close())

	require.Equal(t, 1, srv.sends(capUuidA))
	_, failures := out.counts()
	require.Len(t, failures, 1)
	var reqErr *CaptureRequestError
	require.ErrorAs(t, failures[0], &reqErr)
	require.Equal(t, http.StatusRequestEntityTooLarge, reqErr.StatusCode)
}

func TestExhaustedDropsCountTheSizeResentAttempt(t *testing.T) {
	cases := []struct {
		name  string
		after func(ids []string) aiResponse
	}{
		{"retry results", func(ids []string) aiResponse {
			return aiResponse{body: fmt.Sprintf(`{"results":{%q:{"result":"retry"}}}`, ids[0])}
		}},
		{"retryable status", func([]string) aiResponse { return aiResponse{status: http.StatusServiceUnavailable} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScriptedAIServer(t, func(n int, ids []string) aiResponse {
				if n == 0 {
					return aiResponse{body: tooBigBody(ids[0], 5_000_000, 6_000_000)}
				}
				return tc.after(ids)
			})
			logs := &warnLines{}
			c, out := capTestClient(t, srv.URL, func(cfg *Config) {
				cfg.MaxRetries = Ptr(1)
				cfg.Logger = logs
			})

			sendAndWait(t, c, aiEvent(capUuidA, 1000, true))
			require.Eventually(t, func() bool {
				_, failures := out.counts()
				return len(failures) == 1
			}, 5*time.Second, time.Millisecond)
			require.NoError(t, c.Close())

			require.Equal(t, 3, srv.sends(capUuidA))
			_, failures := out.counts()
			require.Len(t, failures, 1)
			var dropLines []string
			for _, line := range logs.errorSnapshot() {
				if strings.Contains(line, "dropped after") {
					dropLines = append(dropLines, line)
				}
			}
			require.Len(t, dropLines, 1)
			require.Contains(t, dropLines[0], "after 3 attempts")
		})
	}
}
