package posthog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Helper type used to implement the io.Reader interface on function values.
type readFunc func([]byte) (int, error)

func (f readFunc) Read(b []byte) (int, error) { return f(b) }

// Helper type used to implement the http.RoundTripper interface on function
// values.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f roundTripperFunc) CancelRequest(r *http.Request) {}

// Instances of this type are used to mock the client callbacks in unit tests.
type testCallback struct {
	success func(APIMessage)
	failure func(APIMessage, error)
}

func (c testCallback) Success(m APIMessage) {
	if c.success != nil {
		c.success(m)
	}
}

func (c testCallback) Failure(m APIMessage, e error) {
	if c.failure != nil {
		c.failure(m, e)
	}
}

// Instances of this type are used to mock the client logger in unit tests.
type testLogger struct {
	logf   func(string, ...interface{})
	errorf func(string, ...interface{})
}

func (l testLogger) Debugf(format string, args ...interface{}) { l.writeLog(l.logf, format, args...) }
func (l testLogger) Logf(format string, args ...interface{})   { l.writeLog(l.logf, format, args...) }
func (l testLogger) Warnf(format string, args ...interface{})  { l.writeLog(l.logf, format, args...) }
func (l testLogger) Errorf(format string, args ...interface{}) { l.writeLog(l.errorf, format, args...) }

func (l testLogger) writeLog(fn func(string, ...interface{}), format string, args ...interface{}) {
	if fn != nil {
		fn(format, args...)
	}
}

func TestNew_BlankAPIKeyReturnsDisabledClient(t *testing.T) {
	client, err := New(" \n\t ")
	require.NoError(t, err)
	require.IsType(t, &noopClient{}, client)
	require.ErrorIs(t, client.Close(), ErrSDKDisabled)
}

func TestNew_TrimsAPIKey(t *testing.T) {
	c, err := New(" \n test-api-key\t ")
	require.NoError(t, err)
	require.Equal(t, "test-api-key", c.(*client).key)
	require.NoError(t, c.Close())
}

func TestNewWithConfig_DisabledClient(t *testing.T) {
	cases := []struct {
		name   string
		apiKey string
		logged string
	}{
		{name: "empty", apiKey: "", logged: "apiKey is empty after trimming whitespace"},
		{name: "whitespace", apiKey: " \n\t ", logged: "apiKey is empty after trimming whitespace"},
		{name: "personal_api_key", apiKey: " phx_abc123 ", logged: "apiKey is a personal API key"},
	}
	for _, tc := range cases {
		for _, secretConfig := range []Config{
			{},
			{SecretKey: "test-secret-key"},
			{PersonalApiKey: "test-personal-key"},
		} {
			t.Run(fmt.Sprintf("%s/secret=%s/personal=%s", tc.name, secretConfig.SecretKey, secretConfig.PersonalApiKey), func(t *testing.T) {
				var requests atomic.Int64
				var failures atomic.Int64
				var errorLogs []string
				config := secretConfig
				config.BatchSize = 1
				config.Interval = time.Millisecond
				config.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
					requests.Add(1)
					return nil, testError
				})
				config.Callback = testCallback{failure: func(APIMessage, error) { failures.Add(1) }}
				config.Logger = testLogger{
					logf: t.Logf,
					errorf: func(format string, args ...interface{}) {
						errorLogs = append(errorLogs, fmt.Sprintf(format, args...))
					},
				}

				client, err := NewWithConfig(tc.apiKey, config)
				require.NoError(t, err)
				require.IsType(t, &noopClient{}, client)
				require.Len(t, errorLogs, 1)
				require.Contains(t, errorLogs[0], tc.logged)
				require.Contains(t, errorLogs[0], ErrSDKDisabled.Error())
				require.NotContains(t, errorLogs[0], "abc123")

				requireDisabledClient(t, client)
				require.Zero(t, requests.Load())
				require.Zero(t, failures.Load())
			})
		}
	}
}

func TestNewWithConfig_ConfigDisabledStartsNothing(t *testing.T) {
	for _, secretConfig := range []Config{
		{},
		{SecretKey: "test-secret-key"},
		{PersonalApiKey: "test-personal-key"},
	} {
		t.Run(fmt.Sprintf("secret=%s/personal=%s", secretConfig.SecretKey, secretConfig.PersonalApiKey), func(t *testing.T) {
			var requests atomic.Int64
			var errorLogs atomic.Int64
			config := secretConfig
			config.Disabled = true
			config.BatchSize = 1
			config.Interval = time.Millisecond
			config.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
				requests.Add(1)
				return nil, testError
			})
			config.Logger = testLogger{logf: t.Logf, errorf: func(string, ...interface{}) { errorLogs.Add(1) }}

			client, err := NewWithConfig("test-api-key", config)
			require.NoError(t, err)
			requireDisabledMethods(t, client)
			require.NoError(t, client.Close())
			require.ErrorIs(t, client.Close(), ErrClosed)
			require.Zero(t, requests.Load())
			require.Zero(t, errorLogs.Load())
		})
	}
}

// requireDisabledClient checks that every Client method returns its default
// value and ErrSDKDisabled.
func requireDisabledClient(t *testing.T, client Client) {
	t.Helper()
	ctx := context.Background()
	requireDisabledMethods(t, client)
	require.ErrorIs(t, client.Flush(), ErrSDKDisabled)
	require.ErrorIs(t, client.FlushWithContext(ctx), ErrSDKDisabled)
	require.ErrorIs(t, client.Close(), ErrSDKDisabled)
	require.ErrorIs(t, client.CloseWithContext(ctx), ErrSDKDisabled)
}

// requireDisabledMethods checks that every Client method that sends data or
// evaluates flags returns its default value and ErrSDKDisabled.
func requireDisabledMethods(t *testing.T, client Client) {
	t.Helper()
	event := Capture{DistinctId: "test-user", Event: "test-event"}
	require.ErrorIs(t, client.Enqueue(event), ErrSDKDisabled)
	require.ErrorIs(t, client.EnqueueAI(Capture{DistinctId: "test-user", Event: "$ai_generation"}), ErrSDKDisabled)

	isEnabled, err := client.IsFeatureEnabled(FeatureFlagPayload{Key: "test-flag", DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Equal(t, false, isEnabled)

	flag, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "test-flag", DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Equal(t, false, flag)

	result, err := client.GetFeatureFlagResult(FeatureFlagPayload{Key: "test-flag", DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.NotNil(t, result)
	require.False(t, result.Enabled)
	result.Enabled = true
	again, _ := client.GetFeatureFlagResult(FeatureFlagPayload{Key: "test-flag", DistinctId: "other-user"})
	require.False(t, again.Enabled, "one caller's change reached another caller")

	payload, err := client.GetFeatureFlagPayload(FeatureFlagPayload{Key: "test-flag", DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, payload)

	remoteConfigPayload, err := client.GetRemoteConfigPayload("test-flag")
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, remoteConfigPayload)

	allFlags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.Empty(t, allFlags)
	allFlags["fallback"] = true
	allFlagsAgain, _ := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "other-user"})
	require.Empty(t, allFlagsAgain, "one caller's change reached another caller")

	evaluations, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "test-user"})
	require.ErrorIs(t, err, ErrSDKDisabled)
	require.NotNil(t, evaluations)
	require.Empty(t, evaluations.Keys())

	require.ErrorIs(t, client.ReloadFeatureFlags(), ErrSDKDisabled)
}

func TestNewWithConfig_TrimsWhitespaceSensitiveInputsInRequests(t *testing.T) {
	var (
		mu                sync.Mutex
		captureAPIKey     string
		remoteConfigToken string
		remoteConfigAuth  string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/flags/definitions"):
			if got := r.Header.Get("Authorization"); got != "Bearer test-personal-key" {
				t.Errorf("Expected Authorization header 'Bearer test-personal-key', got %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"flags": [], "group_type_mapping": {}}`))
		case strings.HasPrefix(r.URL.Path, capturePath):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("Failed to read capture body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			// The project API key authenticates via Bearer, not a body field.
			mu.Lock()
			captureAPIKey = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Unlock()
			writeCaptureOK(w, body)
		case strings.Contains(r.URL.Path, "/remote_config"):
			mu.Lock()
			remoteConfigToken = r.URL.Query().Get("token")
			remoteConfigAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`"ok"`))
		default:
			t.Errorf("Unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := NewWithConfig(" \n test-api-key\t ", Config{
		PersonalApiKey: " \ttest-personal-key\n ",
		Endpoint:       " \n" + server.URL + "\t ",
		BatchSize:      1,
	})
	require.NoError(t, err)

	payload, err := client.GetRemoteConfigPayload("test-flag")
	require.NoError(t, err)
	require.Equal(t, "ok", payload)

	require.NoError(t, client.Enqueue(Capture{DistinctId: "test-user", Event: "test-event"}))
	require.NoError(t, client.Close())

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "test-api-key", captureAPIKey)
	require.Equal(t, "test-api-key", remoteConfigToken)
	require.Equal(t, "Bearer test-personal-key", remoteConfigAuth)
}

func TestRemoteConfigAuthUsesResolvedSecretKey(t *testing.T) {
	cases := []struct {
		name     string
		config   Config
		wantAuth string
	}{
		{"secret key", Config{SecretKey: "phs_secret"}, "Bearer phs_secret"},
		{"personal api key fallback", Config{PersonalApiKey: "phx_personal"}, "Bearer phx_personal"},
		{"secret key wins", Config{SecretKey: "phs_secret", PersonalApiKey: "phx_personal"}, "Bearer phs_secret"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`"ok"`))
			}))
			defer server.Close()

			tc.config.Endpoint = server.URL
			c := &client{Config: tc.config, key: "test-api-key", http: http.Client{}}

			payload, err := c.makeRemoteConfigRequest("test-flag")
			require.NoError(t, err)
			require.Equal(t, "ok", payload)
			require.Equal(t, tc.wantAuth, gotAuth)
		})
	}
}

func TestSecretKeyRequestsGoToAppHostNotEndpoint(t *testing.T) {
	const secretKey = "phs_secret"
	var (
		mu           sync.Mutex
		proxyPaths   []string
		appHostPaths []string
	)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), secretKey) {
			t.Errorf("proxy got the secret key on %s", r.URL.Path)
		}
		mu.Lock()
		proxyPaths = append(proxyPaths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	appHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secretKey {
			t.Errorf("app host Authorization = %q on %s", got, r.URL.Path)
		}
		mu.Lock()
		appHostPaths = append(appHostPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/remote_config") {
			_, _ = w.Write([]byte(`"ok"`))
			return
		}
		_, _ = w.Write([]byte(`{"flags": [], "group_type_mapping": {}}`))
	}))
	defer appHost.Close()

	client, err := NewWithConfig("phc_test", Config{
		Endpoint:             proxy.URL,
		AppHost:              appHost.URL,
		AllowInsecureAppHost: true,
		SecretKey:            secretKey,
		BatchSize:            1,
	})
	require.NoError(t, err)

	payload, err := client.GetRemoteConfigPayload("test-flag")
	require.NoError(t, err)
	require.Equal(t, "ok", payload)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(appHostPaths, "/flags/definitions")
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, client.Enqueue(Capture{DistinctId: "test-user", Event: "test-event"}))
	require.NoError(t, client.Close())

	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, appHostPaths, "/api/projects/@current/feature_flags/test-flag/remote_config")
	require.Equal(t, []string{"/i/v1/analytics/events"}, proxyPaths)
}

func TestSecretKeyRequestsRefuseRedirects(t *testing.T) {
	const (
		secretKey = "phs_secret"
		appHost   = "https://analytics.example.com"
	)
	redirects := []struct {
		name   string
		target string
	}{
		{name: "to a subdomain at Endpoint", target: "https://ingest.analytics.example.com"},
		{name: "to another port", target: "https://analytics.example.com:8443"},
		{name: "from https to http", target: "http://analytics.example.com"},
	}
	credentials := []struct {
		name   string
		config Config
	}{
		{name: "SecretKey", config: Config{SecretKey: secretKey}},
		{name: "PersonalApiKey", config: Config{PersonalApiKey: secretKey}},
	}
	for _, redirect := range redirects {
		for _, credential := range credentials {
			t.Run(redirect.name+"/"+credential.name, func(t *testing.T) {
				var (
					mu           sync.Mutex
					appHostPaths []string
					leaked       []string
				)
				transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					mu.Lock()
					defer mu.Unlock()
					switch r.URL.Scheme + "://" + r.URL.Host {
					case appHost:
						appHostPaths = append(appHostPaths, r.URL.Path)
						rec.Header().Set("Location", redirect.target+r.URL.RequestURI())
						rec.WriteHeader(http.StatusFound)
					case redirect.target:
						if strings.Contains(r.Header.Get("Authorization"), secretKey) {
							leaked = append(leaked, r.URL.Path)
						}
						rec.Header().Set("Content-Type", "application/json")
						_, _ = rec.WriteString(`"ok"`)
					default:
						rec.WriteHeader(http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				config := credential.config
				config.Endpoint = "https://ingest.analytics.example.com"
				config.AppHost = appHost
				config.Transport = transport
				client, err := NewWithConfig("phc_test", config)
				require.NoError(t, err)

				_, err = client.GetRemoteConfigPayload("test-flag")
				require.Error(t, err)
				require.NotContains(t, err.Error(), secretKey)
				require.Eventually(t, func() bool {
					mu.Lock()
					defer mu.Unlock()
					return slices.Contains(appHostPaths, "/flags/definitions")
				}, 5*time.Second, 10*time.Millisecond)
				require.NoError(t, client.Close())

				mu.Lock()
				defer mu.Unlock()
				require.Empty(t, leaked)
			})
		}
	}
}

var _ Message = (*testErrorMessage)(nil)

// Instances of this type are used to force message validation errors in unit
// tests.
type testErrorMessage struct{}
type testAPIErrorMessage struct{}

func (m testErrorMessage) internal() {
}

func (m testErrorMessage) Validate() error { return testError }

func (m testErrorMessage) APIfy() APIMessage {
	return testAPIErrorMessage{}
}

func (m testErrorMessage) apifyEvent() apiEvent {
	return apiEvent{event: "test_error", uuid: "test", distinctId: "test"}
}

var (
	// A control error returned by mock functions to emulate a failure.
	//lint:ignore ST1012 variable name is fine :D
	testError = errors.New("test error")

	// HTTP transport that always succeeds. A 200 whose body is not a results
	// map is terminal, so capture requests get a real results body.
	testTransportOK = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		if strings.HasPrefix(r.URL.Path, capturePath) && r.Body != nil {
			reqBody, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			body = allOkResultsBody(reqBody)
		}
		return &http.Response{
			Status:     http.StatusText(http.StatusOK),
			StatusCode: http.StatusOK,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})

	testTransportFeatureFlagsOK = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			body = fixture("feature_flag/test-simple-flag.json")
		}
		return &http.Response{
			Status:     http.StatusText(http.StatusOK),
			StatusCode: http.StatusOK,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})

	// HTTP transport that sleeps for a little while and eventually succeeds.
	testTransportDelayed = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		time.Sleep(10 * time.Millisecond)
		return testTransportOK.RoundTrip(r)
	})

	// HTTP transport that always returns a 400.
	testTransportBadRequest = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     http.StatusText(http.StatusBadRequest),
			StatusCode: http.StatusBadRequest,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	// HTTP transport that always returns a 400 with an erroring body reader.
	testTransportBodyError = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     http.StatusText(http.StatusBadRequest),
			StatusCode: http.StatusBadRequest,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(readFunc(func(b []byte) (int, error) { return 0, testError })),
			Request:    r,
		}, nil
	})

	// HTTP transport that always return an error.
	testTransportError = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return nil, testError
	})
)

func fixture(name string) string {
	f, err := os.Open(filepath.Join("fixtures", name))
	if err != nil {
		panic(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func assertJSONEqual(t *testing.T, expected, actual string) {
	t.Helper()

	var expectedJSON, actualJSON interface{}
	require.NoError(t, json.Unmarshal([]byte(expected), &expectedJSON))
	require.NoError(t, json.Unmarshal([]byte(actual), &actualJSON))

	if diff := cmp.Diff(expectedJSON, actualJSON); diff != "" {
		t.Errorf("payload mismatch (-expected +actual):\n%s", diff)
	}
}

func assertPayloadEqual(t *testing.T, expected, actual string) {
	t.Helper()

	sysCtx := getSystemContext().ToProperties()

	var expectedJSON, actualJSON map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(expected), &expectedJSON))
	require.NoError(t, json.Unmarshal([]byte(actual), &actualJSON))

	batch, ok := expectedJSON["batch"].([]interface{})
	require.True(t, ok, "expected JSON missing 'batch' array")
	for _, item := range batch {
		event, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		props, ok := event["properties"].(map[string]interface{})
		if !ok {
			continue
		}
		for _, key := range []string{"$os", "$os_version", "$os_distro", "$go_version"} {
			if props[key] != "IGNORED" {
				continue
			}
			if value, exists := sysCtx[key]; exists {
				props[key] = value
			} else {
				delete(props, key)
			}
		}
	}

	if diff := cmp.Diff(expectedJSON, actualJSON); diff != "" {
		t.Errorf("payload mismatch (-expected +actual):\n%s", diff)
	}
}

func mockTime() time.Time {
	// time.Unix(0, 0) fails on Circle
	return time.Date(2009, time.November, 10, 23, 0, 0, 0, time.UTC)
}

func mockServer() (chan []byte, *httptest.Server) {
	done := make(chan []byte, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := bytes.NewBuffer(nil)
		io.Copy(buf, r.Body)

		var v interface{}
		err := json.Unmarshal(buf.Bytes(), &v)
		if err != nil {
			panic(err)
		}

		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			panic(err)
		}

		select {
		case done <- b:
			writeCaptureOK(w, buf.Bytes())
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			http.Error(w, "test did not consume request", http.StatusServiceUnavailable)
		}
	}))

	return done, server
}

func ExampleCapture() {
	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		BatchSize: 1,
		now:       mockTime,
	})
	defer client.Close()

	client.Enqueue(Capture{
		Uuid:       "00000000-0000-0000-0000-000000000000",
		Event:      "Download",
		DistinctId: "123456",
		Properties: Properties{
			"application": "PostHog Go",
			"version":     "1.0.0",
		},
		SendFeatureFlags: SendFeatureFlags(false),
	})

	fmt.Printf("%s\n", <-body)
}

func TestCaptureNoProperties(t *testing.T) {
	defer func() {
		// Ensure that the test doesn't panic.
		if recover() != nil {
			t.Error("shouldnt have panicked when merging properties into nil properties")
		}
	}()

	_, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:               server.URL,
		BatchSize:              1,
		now:                    mockTime,
		DefaultEventProperties: NewProperties().Set("service", "api"),
	})
	defer client.Close()

	client.Enqueue(Capture{
		Event:            "Download",
		DistinctId:       "123456",
		SendFeatureFlags: SendFeatureFlags(false),
	})
}

func completeExceptionSnapshot() Exception {
	completeFingerprint := "fingerprint-server-snapshot"
	handled, synthetic := false, true
	return Exception{
		Uuid:       "00000000-0000-0000-0000-000000000014",
		DistinctId: "exception-user",
		Timestamp:  time.Date(2025, 8, 12, 9, 10, 11, 0, time.UTC),
		Properties: Properties{
			"$lib":                   "custom-lib",
			"$lib_version":           "custom-version",
			"$is_server":             false,
			"distinct_id":            "custom-distinct-id",
			"$geoip_disable":         false,
			"$debug_images":          "custom-debug-images",
			"$exception_list":        "custom-exception-list",
			"$exception_fingerprint": "custom-fingerprint",
			"$os":                    "custom-os",
			"custom_property":        "custom-value",
		},
		DebugImages: []DebugImage{{
			Type:        "elf",
			DebugID:     "01234567-89ab-cdef-0123-456789abcdef",
			CodeID:      "0123456789abcdef",
			ImageAddr:   "0x400000",
			ImageSize:   4096,
			ImageVmaddr: "0x0",
			CodeFile:    "/srv/app/server",
			Arch:        "arm64",
		}},
		ExceptionList: []ExceptionItem{{
			Type:      "SyntheticError",
			Value:     "deterministic failure",
			Mechanism: &ExceptionMechanism{Handled: &handled, Synthetic: &synthetic},
			Stacktrace: &ExceptionStacktrace{
				Type: "raw",
				Frames: []StackFrame{{
					Filename:        "/srv/app/handler.go",
					LineNo:          42,
					Function:        "example.com/app.Handle",
					InApp:           true,
					Synthetic:       false,
					Platform:        "native",
					Lang:            "go",
					InstructionAddr: "0x401234",
					SymbolAddr:      "0x401000",
					ImageAddr:       "0x400000",
					ClientResolved:  true,
					Inline:          true,
				}},
			},
		}},
		ExceptionFingerprint: &completeFingerprint,
	}
}

func TestEnqueue(t *testing.T) {
	f, tv := false, true
	tests := map[string]struct {
		ref          string
		msg          Message
		disableGeoIP *bool
	}{

		"identify-default-geoip": {
			strings.TrimSpace(fixture("test-enqueue-identify.json")),
			Identify{
				Uuid:       "00000000-0000-0000-0000-000000000002",
				DistinctId: "B",
				Properties: Properties{"email": "hey@posthog.com"},
			},
			nil,
		},

		"captureWithDisableGeoIP": {
			strings.TrimSpace(fixture("test-enqueue-capture-with-disable-geoip.json")),
			Capture{
				Uuid:       "00000000-0000-0000-0000-000000000011",
				Event:      "Download",
				DistinctId: "123456",
				Properties: Properties{
					"application": "PostHog Go",
					"version":     "1.0.0",
				},
				SendFeatureFlags: SendFeatureFlags(false),
			},
			&tv,
		},

		"capture-property-precedence": {
			strings.TrimSpace(fixture("test-enqueue-capture-property-precedence.json")),
			Capture{
				Uuid:       "00000000-0000-0000-0000-000000000013",
				Event:      "property-precedence",
				DistinctId: "capture-user",
				Properties: Properties{
					"collision":      "event-value",
					"event_only":     "event-value",
					"$lib":           "event-lib",
					"$lib_version":   "event-version",
					"$is_server":     false,
					"$geoip_disable": false,
					"$os":            "event-os",
					"$os_version":    "event-os-version",
					"$go_version":    "event-go-version",
				},
				SendFeatureFlags: SendFeatureFlags(false),
			},
			&tv,
		},

		"capture-zero-values": {
			strings.TrimSpace(fixture("test-enqueue-capture-zero-values.json")),
			Capture{
				Uuid:       "00000000-0000-0000-0000-000000000012",
				Event:      "zero-values",
				DistinctId: "capture-user",
				Properties: Properties{
					"nil_value":    nil,
					"empty_string": "",
					"false_value":  false,
					"empty_array":  []string{},
					"empty_object": Properties{},
				},
				SendFeatureFlags: SendFeatureFlags(false),
			},
			&f,
		},

		"*capture": {
			strings.TrimSpace(fixture("test-enqueue-capture-with-uuid.json")),
			&Capture{
				Uuid:       "11111111-1111-1111-1111-111111111111",
				Event:      "Download",
				DistinctId: "123456",
				Properties: Properties{
					"application": "PostHog Go",
					"version":     "1.0.0",
				},
				SendFeatureFlags: SendFeatureFlags(false),
			},
			&tv,
		},
	}

	defaultEventProperties := map[string]Properties{
		"capture-property-precedence": {
			"collision":      "default-value",
			"default_only":   "default-value",
			"$lib":           "default-lib",
			"$lib_version":   "default-version",
			"$is_server":     false,
			"$geoip_disable": false,
			"$os":            "default-os",
		},
	}
	isServer := map[string]*bool{"capture-zero-values": &f}

	body, server := mockServer()
	defer server.Close()

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
				Endpoint:               server.URL,
				Verbose:                true,
				Logger:                 toLogger(t),
				BatchSize:              1,
				now:                    mockTime,
				DisableGeoIP:           test.disableGeoIP,
				IsServer:               isServer[name],
				DefaultEventProperties: defaultEventProperties[name],
			})
			defer client.Close()

			if err := client.Enqueue(test.msg); err != nil {
				t.Error(err)
				return
			}

			assertPayloadEqual(t, test.ref, string(awaitTestValue(t, body)))
		})
	}
}

func TestEnqueueCaptureEventFamily(t *testing.T) {
	const apiKey = "phc_snapshot_project_key"
	body := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != capturePath {
			t.Errorf("capture path = %q, want %q", r.URL.Path, capturePath)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer "+apiKey; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read capture body: %v", err)
		}
		body <- payload
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":{
			"00000000-0000-0000-0000-000000000021":{"result":"ok"},
			"00000000-0000-0000-0000-000000000022":{"result":"ok"},
			"00000000-0000-0000-0000-000000000023":{"result":"ok"},
			"00000000-0000-0000-0000-000000000024":{"result":"ok"},
			"00000000-0000-0000-0000-000000000025":{"result":"ok"},
			"00000000-0000-0000-0000-000000000014":{"result":"ok"}
		}}`))
	}))
	defer server.Close()

	client, err := NewWithConfig(apiKey, Config{
		Endpoint:  server.URL,
		BatchSize: 6,
		now:       mockTime,
	})
	require.NoError(t, err)
	defer client.Close()

	timestamp := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	messages := []Message{
		Capture{
			Uuid:       "00000000-0000-0000-0000-000000000021",
			Event:      "snapshot-capture",
			DistinctId: "user-21",
			Timestamp:  timestamp,
			Groups:     Groups{"company": "acme"},
			Properties: Properties{
				"plan":                       "enterprise",
				propertyCookielessMode:       false,
				propertyIgnoreSentAt:         true,
				propertyProductTourId:        "tour-21",
				propertyProcessPersonProfile: false,
				propertySessionID:            "session-21",
				propertyWindowID:             "window-21",
			},
			SendFeatureFlags: SendFeatureFlags(false),
		},
		Identify{
			Uuid:       "00000000-0000-0000-0000-000000000022",
			DistinctId: "user-22",
			Timestamp:  timestamp.Add(time.Second),
			Properties: Properties{"email": "user-22@example.com", "verified": false},
		},
		GroupIdentify{
			Uuid:      "00000000-0000-0000-0000-000000000023",
			Type:      "company",
			Key:       "acme",
			Timestamp: timestamp.Add(2 * time.Second),
			Properties: Properties{
				"name": "Acme, Inc.",
				"tags": []string{"server", "snapshot"},
			},
		},
		Alias{
			Uuid:       "00000000-0000-0000-0000-000000000024",
			DistinctId: "user-24",
			Alias:      "anonymous-24",
			Timestamp:  timestamp.Add(3 * time.Second),
		},
		Exception{
			Uuid:       "00000000-0000-0000-0000-000000000025",
			DistinctId: "user-25",
			Timestamp:  timestamp.Add(4 * time.Second),
			Properties: Properties{"request_id": "request-25"},
			ExceptionList: []ExceptionItem{{
				Type:  "SnapshotError",
				Value: "synthetic exception",
			}},
		},
		completeExceptionSnapshot(),
	}
	for _, message := range messages {
		require.NoError(t, client.Enqueue(message))
	}

	select {
	case payload := <-body:
		assertPayloadEqual(t, strings.TrimSpace(fixture("test-enqueue-event-family.json")), string(payload))
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for request")
	}
}

func TestFlagsRequestSnapshots(t *testing.T) {
	deviceID := "device-31"
	tests := []struct {
		name             string
		fixture          string
		distinctID       string
		deviceID         *string
		groups           Groups
		personProperties Properties
		groupProperties  map[string]Properties
		disableGeoIP     bool
		flagKeys         []string
	}{
		{
			name:             "complete",
			fixture:          "test-enqueue-flags-request.json",
			distinctID:       "user-31",
			deviceID:         &deviceID,
			groups:           Groups{"company": "acme", "project": "snapshot"},
			personProperties: Properties{"email": "user-31@example.com", "staff": false},
			groupProperties: map[string]Properties{
				"company": {"plan": "enterprise", "seats": 42},
				"project": {"active": true},
			},
			disableGeoIP: true,
			flagKeys:     []string{"server-snapshot", "beta-api"},
		},
		{
			name:       "zero-values",
			fixture:    "test-enqueue-flags-request-zero-values.json",
			distinctID: "user-32",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				if r.URL.Path != "/flags/" {
					t.Errorf("flags path = %q, want /flags/", r.URL.Path)
				}
				if got := r.URL.Query().Get("v"); got != "2" {
					t.Errorf("flags version = %q, want 2", got)
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read flags body: %v", err)
				}
				body <- payload
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"featureFlags":{},"featureFlagPayloads":{}}`))
			}))
			defer server.Close()

			flagsClient, err := newFlagsClient("phc_snapshot_project_key", server.URL, http.Client{}, time.Second, toLogger(t), Ptr(0))
			require.NoError(t, err)
			_, err = flagsClient.makeFlagsRequest(
				test.distinctID,
				test.deviceID,
				test.groups,
				test.personProperties,
				test.groupProperties,
				nil,
				test.disableGeoIP,
				test.flagKeys,
			)
			require.NoError(t, err)

			assertJSONEqual(t, strings.TrimSpace(fixture(test.fixture)), string(awaitTestValue(t, body)))
		})
	}
}

// TestEnqueue_UUID_PreSupplied verifies that valid user-provided UUIDs are
// preserved on outgoing events for all message types.
func TestEnqueue_UUID_PreSupplied(t *testing.T) {
	tests := []struct {
		name string
		msg  Message
		uuid string
	}{
		{
			name: "Capture",
			msg:  Capture{Uuid: "f47ac10b-58cc-11cf-a567-0e02b2c3d479", Event: "test", DistinctId: "user1"},
			uuid: "f47ac10b-58cc-11cf-a567-0e02b2c3d479",
		},
		{
			name: "Alias",
			msg:  Alias{Uuid: "f47ac10b-58cc-31cf-a567-0e02b2c3d479", Alias: "new", DistinctId: "user1"},
			uuid: "f47ac10b-58cc-31cf-a567-0e02b2c3d479",
		},
		{
			name: "Identify",
			msg:  Identify{Uuid: "33333333-3333-4333-8333-333333333333", DistinctId: "user1"},
			uuid: "33333333-3333-4333-8333-333333333333",
		},
		{
			name: "GroupIdentify",
			msg:  GroupIdentify{Uuid: "f47ac10b-58cc-51cf-a567-0e02b2c3d479", Type: "company", Key: "acme"},
			uuid: "f47ac10b-58cc-51cf-a567-0e02b2c3d479",
		},
		{
			name: "Exception",
			msg: Exception{
				Uuid:       "01890fdb-39d5-7d72-a7dc-1b022b2f7111",
				DistinctId: "user1",
				ExceptionList: []ExceptionItem{
					{Type: "Error", Value: "test error"},
				},
			},
			uuid: "01890fdb-39d5-7d72-a7dc-1b022b2f7111",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			cli, _ := NewWithConfig("test-key", Config{
				Endpoint:  server.URL,
				BatchSize: 1,
				now:       mockTime,
			})
			defer cli.Close()

			err := cli.Enqueue(tt.msg)
			require.NoError(t, err)

			// Read the body sent to the server
			select {
			case res := <-body:
				require.Contains(t, string(res), tt.uuid,
					"pre-supplied UUID should be preserved in request body")
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for request")
			}
		})
	}
}

// TestEnqueue_UUID_InvalidPreSupplied verifies that invalid user-provided UUIDs
// are replaced with generated UUIDs instead of being sent as-is.
func TestEnqueue_UUID_InvalidPreSupplied(t *testing.T) {
	tests := []struct {
		name        string
		msg         Message
		invalidUUID string
	}{
		{
			name:        "Capture",
			msg:         Capture{Uuid: "not-a-uuid-capture", Event: "test", DistinctId: "user1"},
			invalidUUID: "not-a-uuid-capture",
		},
		{
			name:        "Alias",
			msg:         Alias{Uuid: "not-a-uuid-alias", Alias: "new", DistinctId: "user1"},
			invalidUUID: "not-a-uuid-alias",
		},
		{
			name:        "Identify",
			msg:         Identify{Uuid: "not-a-uuid-identify", DistinctId: "user1"},
			invalidUUID: "not-a-uuid-identify",
		},
		{
			name:        "GroupIdentify",
			msg:         GroupIdentify{Uuid: "not-a-uuid-group", Type: "company", Key: "acme"},
			invalidUUID: "not-a-uuid-group",
		},
		{
			name: "Exception",
			msg: Exception{
				Uuid:       "not-a-uuid-exception",
				DistinctId: "user1",
				ExceptionList: []ExceptionItem{
					{Type: "Error", Value: "test error"},
				},
			},
			invalidUUID: "not-a-uuid-exception",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			log := &capturingLogger{}
			cli, _ := NewWithConfig("test-key", Config{
				Endpoint:  server.URL,
				BatchSize: 1,
				Logger:    log,
				now:       mockTime,
			})
			defer cli.Close()

			err := cli.Enqueue(tt.msg)
			require.NoError(t, err)

			select {
			case res := <-body:
				gotUUID := requireValidUUIDInBatch(t, res)
				require.NotEqual(t, tt.invalidUUID, gotUUID,
					"invalid pre-supplied UUID should not be preserved in request body")
				require.Equal(t, []string{invalidEventUUIDWarning}, log.warnings())
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for request")
			}
		})
	}
}

// TestEnqueue_UUID_AutoGenerated verifies that UUIDs are auto-generated when
// not provided by the user for all message types.
func TestEnqueue_UUID_AutoGenerated(t *testing.T) {
	for _, tt := range messagesWithoutUUID() {
		t.Run(tt.name, func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			cli, _ := NewWithConfig("test-key", Config{
				Endpoint:  server.URL,
				BatchSize: 1,
				now:       mockTime,
			})
			defer cli.Close()

			err := cli.Enqueue(tt.msg)
			require.NoError(t, err)

			// Read the body sent to the server
			select {
			case res := <-body:
				requireValidUUIDInBatch(t, res)
			case <-time.After(time.Second):
				t.Fatal("timeout waiting for request")
			}
		})
	}
}

// TestEnqueue_UUID_RuleAppliesAfterBeforeSend verifies that a Uuid set in
// BeforeSend follows the same rule as a caller's, so the SDK never sends a
// uuid that makes capture reject the whole batch.
func TestEnqueue_UUID_RuleAppliesAfterBeforeSend(t *testing.T) {
	const upperUUID = "A1B2C3D4-E5F6-4A7B-8C9D-0E1F2A3B4C5D"
	cases := []struct {
		name     string
		hookUUID string
		want     string // empty means any generated uuid
		warnings []string
	}{
		{name: "invalid is replaced with a warning", hookUUID: "not-a-uuid-from-hook", warnings: []string{invalidEventUUIDWarning}},
		{name: "empty is generated silently", hookUUID: ""},
		{name: "valid is normalized", hookUUID: upperUUID, want: strings.ToLower(upperUUID)},
	}

	for _, tc := range cases {
		for _, tt := range messagesWithoutUUID() {
			t.Run(tc.name+"/"+tt.name, func(t *testing.T) {
				body, server := mockServer()
				defer server.Close()

				log := &capturingLogger{}
				cli, _ := NewWithConfig("test-key", Config{
					Endpoint:   server.URL,
					BatchSize:  1,
					Logger:     log,
					BeforeSend: func(m Message) Message { return withUUID(m, tc.hookUUID) },
					now:        mockTime,
				})
				defer cli.Close()

				require.NoError(t, cli.Enqueue(tt.msg))

				select {
				case res := <-body:
					gotUUID := requireValidUUIDInBatch(t, res)
					if tc.want != "" {
						require.Equal(t, tc.want, gotUUID)
					}
					require.Equal(t, tc.warnings, log.warnings())
				case <-time.After(time.Second):
					t.Fatal("timeout waiting for request")
				}
			})
		}
	}
}

// messagesWithoutUUID returns one valid message of each type, with no Uuid set.
func messagesWithoutUUID() []struct {
	name string
	msg  Message
} {
	return []struct {
		name string
		msg  Message
	}{
		{
			name: "Capture",
			msg:  Capture{Event: "test", DistinctId: "user1"},
		},
		{
			name: "Alias",
			msg:  Alias{Alias: "new", DistinctId: "user1"},
		},
		{
			name: "Identify",
			msg:  Identify{DistinctId: "user1"},
		},
		{
			name: "GroupIdentify",
			msg:  GroupIdentify{Type: "company", Key: "acme"},
		},
		{
			name: "Exception",
			msg: Exception{
				DistinctId: "user1",
				ExceptionList: []ExceptionItem{
					{Type: "Error", Value: "test error"},
				},
			},
		},
	}
}

func withUUID(msg Message, u string) Message {
	switch m := msg.(type) {
	case Capture:
		m.Uuid = u
		return m
	case Alias:
		m.Uuid = u
		return m
	case Identify:
		m.Uuid = u
		return m
	case GroupIdentify:
		m.Uuid = u
		return m
	case Exception:
		m.Uuid = u
		return m
	}
	panic(fmt.Sprintf("withUUID: unsupported message type %T", msg))
}

func requireValidUUIDInBatch(t *testing.T, body []byte) string {
	t.Helper()

	var payload struct {
		Batch []struct {
			Uuid string `json:"uuid"`
		} `json:"batch"`
	}
	require.NoError(t, json.Unmarshal(body, &payload))
	require.NotEmpty(t, payload.Batch)
	require.NoError(t, uuid.Validate(payload.Batch[0].Uuid))

	return payload.Batch[0].Uuid
}

var _ Message = (*customMessage)(nil)

type customMessage struct {
}
type customAPIMessage struct {
}

func (c *customMessage) internal() {
}

func (c *customMessage) Validate() error {
	return nil
}

func (c *customMessage) APIfy() APIMessage {
	return customAPIMessage{}
}

func (c *customMessage) apifyEvent() apiEvent {
	return apiEvent{event: "custom", uuid: "custom", distinctId: "custom"}
}

func TestEnqueuingCustomTypeFails(t *testing.T) {
	client, err := New("0123456789")
	require.NoError(t, err)
	defer client.Close()
	err = client.Enqueue(&customMessage{})
	require.Error(t, err)
	require.EqualError(t, err, "messages with custom types cannot be enqueued: *posthog.customMessage",
		"invalid/missing error when queuing unsupported message")
}

func TestCaptureWithInterval(t *testing.T) {
	const interval = 100 * time.Millisecond
	var ref = strings.TrimSpace(fixture("test-interval-capture.json"))

	body, server := mockServer()
	defer server.Close()

	t0 := time.Now()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint: server.URL,
		Interval: interval,
		Verbose:  true,
		Logger:   toLogger(t),
		now:      mockTime,
	})
	defer client.Close()

	client.Enqueue(Capture{
		Uuid:       "00000000-0000-0000-0000-000000000012",
		Event:      "Download",
		DistinctId: "123456",
		Properties: Properties{
			"application": "PostHog Go",
			"version":     "1.0.0",
		},
		SendFeatureFlags: SendFeatureFlags(false),
	})

	// Will flush in 100 milliseconds
	assertPayloadEqual(t, ref, string(awaitTestValue(t, body)))

	if t1 := time.Now(); t1.Sub(t0) < interval {
		t.Error("the flushing interval is too short:", interval)
	}
}

func TestCaptureWithTimestamp(t *testing.T) {
	var ref = strings.TrimSpace(fixture("test-timestamp-capture.json"))

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		Verbose:   true,
		Logger:    toLogger(t),
		BatchSize: 1,
		now:       mockTime,
	})
	defer client.Close()

	client.Enqueue(Capture{
		Uuid:       "00000000-0000-0000-0000-000000000013",
		Event:      "Download",
		DistinctId: "123456",
		Properties: Properties{
			"application": "PostHog Go",
			"version":     "1.0.0",
		},
		SendFeatureFlags: SendFeatureFlags(false),
		Timestamp:        time.Date(2015, time.July, 10, 23, 0, 0, 0, time.UTC),
	})

	assertPayloadEqual(t, ref, string(awaitTestValue(t, body)))
}

func TestCaptureWithDefaultProperties(t *testing.T) {
	var ref = strings.TrimSpace(fixture("test-merge-capture.json"))

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:               server.URL,
		Verbose:                true,
		DefaultEventProperties: NewProperties().Set("service", "api"),
		Logger:                 toLogger(t),
		BatchSize:              1,
		now:                    mockTime,
	})
	defer client.Close()

	client.Enqueue(Capture{
		Uuid:       "00000000-0000-0000-0000-000000000014",
		Event:      "Download",
		DistinctId: "123456",
		Properties: Properties{
			"application": "PostHog Go",
			"version":     "1.0.0",
		},
		SendFeatureFlags: SendFeatureFlags(false),
		Timestamp:        time.Date(2015, time.July, 10, 23, 0, 0, 0, time.UTC),
	})

	assertPayloadEqual(t, ref, string(awaitTestValue(t, body)))
}

func TestDefaultEventValuesReachEveryMessageType(t *testing.T) {
	eventOptions := func() Options { return NewOptions().Set("disable_skew_correction", false) }
	tests := []struct {
		msg            Message
		personKey      string
		wantPersonData map[string]interface{}
		identifyStyle  bool
	}{
		{msg: Exception{DistinctId: "user-1", ExceptionList: []ExceptionItem{{Type: "t", Value: "v"}}, Options: eventOptions()}},
		{
			msg:            Identify{DistinctId: "user-1", Properties: NewProperties().Set("email", "user@example.com"), Options: eventOptions()},
			personKey:      "$set",
			wantPersonData: map[string]interface{}{"email": "user@example.com"},
			identifyStyle:  true,
		},
		{msg: Alias{DistinctId: "user-1", Alias: "alias-1", Options: eventOptions()}, identifyStyle: true},
		{
			msg:            GroupIdentify{Type: "company", Key: "k", Properties: NewProperties().Set("name", "Example"), Options: eventOptions()},
			personKey:      "$group_set",
			wantPersonData: map[string]interface{}{"name": "Example"},
			identifyStyle:  true,
		},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%T", tt.msg), func(t *testing.T) {
			body, server := mockServer()
			defer server.Close()

			delivered := make(chan APIMessage, 1)
			client, err := NewWithConfig("test-key", Config{
				Endpoint:               server.URL,
				BatchSize:              1,
				now:                    mockTime,
				DefaultEventProperties: NewProperties().Set("service", "api"),
				DefaultEventOptions:    NewOptions().Set("cookieless_mode", true).Set("disable_skew_correction", true),
				Callback: testCallback{
					success: func(m APIMessage) { delivered <- m },
					failure: func(m APIMessage, _ error) { delivered <- m },
				},
			})
			require.NoError(t, err)
			defer client.Close()

			require.NoError(t, client.Enqueue(tt.msg))

			event := readSingleBatchEvent(t, body)
			properties := requireProperties(t, event)
			require.Equal(t, "api", properties["service"])
			wantOptions := map[string]interface{}{"cookieless_mode": true, "disable_skew_correction": false}
			if tt.identifyStyle {
				wantOptions["process_person_profile"] = true
			}
			require.Equal(t, wantOptions, requireOptions(t, event))
			if tt.personKey != "" {
				require.Equal(t, tt.wantPersonData, properties[tt.personKey])
			}

			var callbackProperties Properties
			switch m := awaitTestValue(t, delivered).(type) {
			case IdentifyInApi:
				callbackProperties = m.Properties
			case GroupIdentifyInApi:
				callbackProperties = m.Properties
			}
			if callbackProperties != nil {
				require.Equal(t, "api", callbackProperties["service"], "the callback message carries the default properties sent on the wire")
			}
		})
	}
}

func TestCaptureMany(t *testing.T) {
	var ref = strings.TrimSpace(fixture("test-many-capture.json"))

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		Verbose:   true,
		Logger:    toLogger(t),
		BatchSize: 3,
		now:       mockTime,
	})
	defer client.Close()

	// UUIDs for the first batch (3 events) - remaining 2 events will be in a second batch
	uuids := []string{
		"00000000-0000-0000-0000-000000000015",
		"00000000-0000-0000-0000-000000000016",
		"00000000-0000-0000-0000-000000000017",
		"00000000-0000-0000-0000-000000000018",
		"00000000-0000-0000-0000-000000000019",
	}
	for i := 0; i < 5; i++ {
		client.Enqueue(Capture{
			Uuid:       uuids[i],
			Event:      "Download",
			DistinctId: "123456",
			Properties: Properties{
				"application": "PostHog Go",
				"version":     i,
			},
			SendFeatureFlags: SendFeatureFlags(false),
		})
	}

	assertPayloadEqual(t, ref, string(awaitTestValue(t, body)))
	require.NoError(t, client.Close())
	var remaining eventBatch
	require.NoError(t, json.Unmarshal(awaitTestValue(t, body), &remaining))
	require.Len(t, remaining.Batch, 2)
	for i, raw := range remaining.Batch {
		var event CaptureInApi
		require.NoError(t, json.Unmarshal(raw, &event))
		require.Equal(t, uuids[i+3], event.Uuid)
	}
}

func TestClientCloseTwice(t *testing.T) {
	client, err := New("0123456789")
	require.NoError(t, err)
	require.NoError(t, client.Close())
	require.EqualError(t, client.Close(), ErrClosed.Error())
	require.EqualError(t, client.Enqueue(Capture{DistinctId: "1", Event: "A"}), ErrClosed.Error())
}

func TestClientConfigError(t *testing.T) {
	client, err := NewWithConfig("0123456789", Config{
		Interval: -1 * time.Second,
	})
	require.Error(t, err, "no error returned when creating a client with an invalid config")
	require.ErrorAs(t, err, &ConfigError{}, "invalid error type returned when creating a client with an invalid config")
	require.Nil(t, client)
}

func TestClientWithPersonalApiKeyClosing(t *testing.T) {
	client, err := NewWithConfig("123", Config{
		PersonalApiKey: "123",
		Transport:      testTransportFeatureFlagsOK,
	})
	require.NoError(t, err)
	require.NoError(t, client.Close())
}

func TestClientEnqueueError(t *testing.T) {
	client, err := New("0123456789")
	require.NoError(t, err)
	defer client.Close()

	if err := client.Enqueue(testErrorMessage{}); err != testError {
		t.Error("invlaid error returned when queueing an invalid message:", err)
	}
}

func TestClientCallback(t *testing.T) {
	reschan := make(chan bool, 1)
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m APIMessage) { reschan <- true },
			func(m APIMessage, e error) { errchan <- e },
		},
		Transport: testTransportOK,
	})

	client.Enqueue(Capture{
		DistinctId: "A",
		Event:      "B",
	})
	client.Close()

	select {
	case <-reschan:
	case err := <-errchan:
		t.Error("failure callback triggered:", err)
	case <-time.After(5 * time.Second):
		t.Fatal("delivery callback did not run")
	}
}

func TestClientMarshalMessageError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m APIMessage, e error) { errchan <- e },
		},
		Transport: testTransportOK,
	})

	// Functions cannot be serializable, this should break the JSON marshaling
	// and trigger the failure callback.
	client.Enqueue(Capture{
		DistinctId: "A",
		Event:      "B",
		Properties: Properties{"invalid": func() {}},
	})
	client.Close()

	if err := awaitTestValue(t, errchan); err == nil {
		t.Error("failure callback not triggered for unserializable message")

	} else {
		// The drop is wrapped so it names its lane; the cause is still reachable.
		var unsupported *json.UnsupportedTypeError
		if !errors.As(err, &unsupported) {
			t.Errorf("invalid error type returned by unserializable message: %T", err)
		}
		var localErr *CaptureLocalError
		if !errors.As(err, &localErr) || localErr.Endpoint != capturePath {
			t.Errorf("expected a CaptureLocalError naming %s, got %v", capturePath, err)
		}
	}
}

func TestClientErrorWithMalformedEndpoint(t *testing.T) {
	_, err := NewWithConfig("0123456789", Config{
		Endpoint:  "://localhost:80", // Malformed endpoint URL.
		Logger:    testLogger{t.Logf, t.Logf},
		Transport: testTransportOK,
	})

	require.ErrorContains(t, err, "invalid endpoint")
}

func TestClientRoundTripperError(t *testing.T) {
	t.Parallel()
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m APIMessage, e error) { errchan <- e },
		},
		Transport: testTransportError,
	})

	client.Enqueue(Capture{DistinctId: "A", Event: "B"})
	client.Close()

	if err := awaitTestValue(t, errchan); err == nil {
		t.Error("failure callback not triggered for an invalid request")

	} else {
		// A transport failure is a *CaptureRequestError wrapping *url.Error.
		var reqErr *CaptureRequestError
		if !errors.As(err, &reqErr) {
			t.Errorf("invalid error returned by round tripper: %T: %s", err, err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			t.Errorf("error does not unwrap to *url.Error: %T: %s", err, err)
		} else if urlErr.Err != testError {
			t.Errorf("invalid error returned by round tripper: %T: %s", urlErr.Err, urlErr.Err)
		}
	}
}

func TestClientRetryError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m APIMessage, e error) { errchan <- e },
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return nil, testError
		}),
		BatchSize:  1,
		RetryAfter: func(i int) time.Duration { return time.Millisecond },
	})

	client.Enqueue(Capture{DistinctId: "A", Event: "B"})

	if err := awaitTestValue(t, errchan); err == nil {
		t.Error("failure callback not triggered for a retry falure")

	} else {
		// A transport failure is a *CaptureRequestError wrapping *url.Error.
		var reqErr *CaptureRequestError
		if !errors.As(err, &reqErr) {
			t.Errorf("invalid error returned by round tripper: %T: %s", err, err)
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			t.Errorf("error does not unwrap to *url.Error: %T: %s", err, err)
		} else if urlErr.Err != testError {
			t.Errorf("invalid error returned by round tripper: %T: %s", urlErr.Err, urlErr.Err)
		}
	}

	client.Close()
}

func TestClientResponse400(t *testing.T) {
	t.Parallel()
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m APIMessage, e error) { errchan <- e },
		},
		// This HTTP transport always return 400's.
		Transport: testTransportBadRequest,
	})

	client.Enqueue(Capture{DistinctId: "A", Event: "B"})
	client.Close()

	require.Error(t, awaitTestValue(t, errchan))
}

func TestClientResponseBodyError(t *testing.T) {
	t.Parallel()
	errchan := make(chan error, 1)

	client, _ := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m APIMessage, e error) { errchan <- e },
		},
		// This HTTP transport always return 400's with an erroring body.
		Transport: testTransportBodyError,
	})

	client.Enqueue(Capture{DistinctId: "A", Event: "B"})
	client.Close()

	if err := awaitTestValue(t, errchan); err == nil {
		t.Error("failure callback not triggered for a 400 response")

	} else {
		// Classified from the status, and must still unwrap to the read error
		// that made the body unusable.
		var reqErr *CaptureRequestError
		if !errors.As(err, &reqErr) {
			t.Errorf("invalid error returned by erroring response body: %T: %s", err, err)
		} else if reqErr.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", reqErr.StatusCode, http.StatusBadRequest)
		}
		if !errors.Is(err, testError) {
			t.Errorf("error must unwrap to the body-read cause, got %#v", err)
		}
	}
}

func TestClientWorkerPool(t *testing.T) {
	successCount := atomic.Int32{}

	client, err := NewWithConfig("0123456789", Config{
		Logger: testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m APIMessage) { successCount.Add(1) },
			func(m APIMessage, e error) { t.Errorf("unexpected failure: %v", e) },
		},
		Transport: testTransportDelayed,
		// Use single worker with small batch size to test sequential processing
		BatchSize:           1,
		MaxEnqueuedRequests: 1,
	})
	require.NoError(t, err)

	// Both messages should succeed with the worker pool (they queue up)
	require.NoError(t, client.Enqueue(Capture{DistinctId: "A", Event: "B"}))
	require.NoError(t, client.Enqueue(Capture{DistinctId: "A", Event: "B"}))
	require.NoError(t, client.Close())

	if successCount.Load() != 2 {
		t.Errorf("expected 2 successful callbacks, got %d", successCount.Load())
	}
}

func TestFeatureFlagsWithNoPersonalApiKey(t *testing.T) {
	// silence Errorf by tossing them in channel and not reading back
	errchan := make(chan error, 1)
	defer close(errchan)

	var logged []string
	client, err := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: " \n\t ",
		Logger: testLogger{
			logf: func(format string, args ...interface{}) {
				logged = append(logged, fmt.Sprintf(format, args...))
			},
			errorf: t.Logf,
		},
		Callback: testCallback{
			func(m APIMessage) {},
			func(m APIMessage, e error) { errchan <- e },
		},
	})
	require.NoError(t, err)
	defer client.Close()

	require.ErrorIs(t, client.ReloadFeatureFlags(), ErrNoPersonalAPIKey)

	payload, err := client.GetRemoteConfigPayload("test-flag")
	require.ErrorIs(t, err, ErrNoPersonalAPIKey)
	require.Empty(t, payload)

	localFlag, err := client.GetFeatureFlag(FeatureFlagPayload{
		Key:                 "test-flag",
		DistinctId:          "test-user",
		OnlyEvaluateLocally: true,
	})
	require.ErrorIs(t, err, ErrNoPersonalAPIKey)
	require.Nil(t, localFlag)

	localFlags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{
		DistinctId:          "test-user",
		OnlyEvaluateLocally: true,
	})
	require.ErrorIs(t, err, ErrNoPersonalAPIKey)
	require.Nil(t, localFlags)

	localEvaluations, err := client.EvaluateFlags(EvaluateFlagsPayload{
		DistinctId:          "test-user",
		OnlyEvaluateLocally: true,
	})
	require.ErrorIs(t, err, ErrNoPersonalAPIKey)
	require.NotNil(t, localEvaluations)
	require.Empty(t, localEvaluations.Keys())

	joinedLogs := strings.Join(logged, "\n")
	require.Contains(t, joinedLogs, "PostHog secret key is not configured; ReloadFeatureFlags requires a SecretKey.")
	require.Contains(t, joinedLogs, "PostHog secret key is not configured; GetRemoteConfigPayload requires a SecretKey.")
	require.Contains(t, joinedLogs, "PostHog secret key is not configured; GetFeatureFlagResult requires a SecretKey.")
	require.Contains(t, joinedLogs, "PostHog secret key is not configured; GetAllFlags requires a SecretKey.")
	require.Contains(t, joinedLogs, "PostHog secret key is not configured; EvaluateFlags requires a SecretKey.")
}

func TestFeatureFlagPublicMethodsKeepDistinctIDConfigError(t *testing.T) {
	client, err := NewWithConfig("test-api-key", Config{})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.IsFeatureEnabled(FeatureFlagPayload{Key: "test-flag"})
	assertDistinctIDConfigError(t, err)

	_, err = client.GetFeatureFlag(FeatureFlagPayload{Key: "test-flag"})
	assertDistinctIDConfigError(t, err)

	_, err = client.GetFeatureFlagResult(FeatureFlagPayload{Key: "test-flag"})
	assertDistinctIDConfigError(t, err)

	_, err = client.GetFeatureFlagPayload(FeatureFlagPayload{Key: "test-flag"})
	assertDistinctIDConfigError(t, err)

	_, err = client.GetAllFlags(FeatureFlagPayloadNoKey{})
	assertDistinctIDConfigError(t, err)
}

func assertDistinctIDConfigError(t *testing.T, err error) {
	t.Helper()
	var configErr ConfigError
	require.ErrorAs(t, err, &configErr)
	require.Equal(t, "DistinctId required", configErr.Reason)
	require.Equal(t, "Distinct Id", configErr.Field)
}

func TestIsFeatureEnabled(t *testing.T) {
	tests := []struct {
		name           string
		flagConfig     FeatureFlagPayload
		mockResponse   string
		expectedResult interface{}
		expectedError  string
	}{
		{
			name: "Feature flag is enabled",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:   `{"featureFlags": {"test-flag": true}}`,
			expectedResult: true,
		},
		{
			name: "Feature flag is disabled",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user456",
			},
			mockResponse:   `{"featureFlags": {"test-flag": false}}`,
			expectedResult: false,
		},
		{
			name: "Feature flag is a string 'true'",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user789",
			},
			mockResponse:   `{"featureFlags": {"test-flag": "true"}}`,
			expectedResult: "true",
		},
		{
			name: "Feature flag is a string 'false'",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user101",
			},
			mockResponse:   `{"featureFlags": {"test-flag": "false"}}`,
			expectedResult: "false",
		},
		{
			name: "Feature flag is a variant string",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user202",
			},
			mockResponse:   `{"featureFlags": {"test-flag": "variant-a"}}`,
			expectedResult: "variant-a",
		},
		{
			name: "Feature flag doesn't exist",
			flagConfig: FeatureFlagPayload{
				Key:        "non-existent-flag",
				DistinctId: "user303",
			},
			mockResponse:   `{"featureFlags": {}}`,
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				if r.URL.Path == "/flags/" {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte(tt.mockResponse))
				} else {
					t.Errorf("Unexpected request to %s", r.URL.Path)
				}
			}))
			defer server.Close()

			client, err := NewWithConfig("test-api-key", Config{Endpoint: server.URL})
			require.NoError(t, err)
			defer client.Close()
			tt.flagConfig.SendFeatureFlagEvents = Ptr(false)
			result, err := client.IsFeatureEnabled(tt.flagConfig)

			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing '%s', got '%v'", tt.expectedError, err)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if result != tt.expectedResult {
					t.Errorf("Expected result %v, got %v", tt.expectedResult, result)
				}
			}
		})
	}
}

func TestDeviceIdInFlagsRequest(t *testing.T) {
	t.Run("GetFeatureFlag passes device_id when provided", func(t *testing.T) {
		var requestData FlagsRequestData
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				body, _ := io.ReadAll(r.Body)
				json.Unmarshal(body, &requestData)
				w.Write([]byte(`{"featureFlags": {"test-flag": true}}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint: server.URL,
		})
		defer client.Close()

		deviceId := "test-device-123"
		_, err := client.GetFeatureFlag(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user-123",
			DeviceId:   &deviceId,
		})

		if err != nil {
			t.Errorf("Expected no error, got: %v", err)
		}
		if requestData.DeviceId == nil {
			t.Error("Expected device_id to be set in request, got nil")
		} else if *requestData.DeviceId != "test-device-123" {
			t.Errorf("Expected device_id 'test-device-123', got: %s", *requestData.DeviceId)
		}
	})

	t.Run("GetFeatureFlag omits device_id when nil", func(t *testing.T) {
		var receivedBody string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				body, _ := io.ReadAll(r.Body)
				receivedBody = string(body)
				w.Write([]byte(`{"featureFlags": {"test-flag": true}}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint: server.URL,
		})
		defer client.Close()

		_, err := client.GetFeatureFlag(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user-123",
		})

		if err != nil {
			t.Errorf("Expected no error, got: %v", err)
		}
		if strings.Contains(receivedBody, "device_id") {
			t.Errorf("Expected request to NOT contain device_id when nil, got: %s", receivedBody)
		}
	})

	t.Run("GetAllFlags passes device_id when provided", func(t *testing.T) {
		var requestData FlagsRequestData
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				body, _ := io.ReadAll(r.Body)
				json.Unmarshal(body, &requestData)
				w.Write([]byte(`{"featureFlags": {"test-flag": true}}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint: server.URL,
		})
		defer client.Close()

		deviceId := "test-device-456"
		_, err := client.GetAllFlags(FeatureFlagPayloadNoKey{
			DistinctId: "user-123",
			DeviceId:   &deviceId,
		})

		if err != nil {
			t.Errorf("Expected no error, got: %v", err)
		}
		if requestData.DeviceId == nil {
			t.Error("Expected device_id to be set in request, got nil")
		} else if *requestData.DeviceId != "test-device-456" {
			t.Errorf("Expected device_id 'test-device-456', got: %s", *requestData.DeviceId)
		}
	})

	t.Run("GetFeatureFlagPayload passes device_id when provided", func(t *testing.T) {
		var requestData FlagsRequestData
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				body, _ := io.ReadAll(r.Body)
				json.Unmarshal(body, &requestData)
				w.Write([]byte(`{"featureFlags": {"test-flag": true}, "featureFlagPayloads": {"test-flag": "payload-value"}}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint: server.URL,
		})
		defer client.Close()

		deviceId := "test-device-789"
		_, err := client.GetFeatureFlagPayload(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user-123",
			DeviceId:   &deviceId,
		})

		if err != nil {
			t.Errorf("Expected no error, got: %v", err)
		}
		if requestData.DeviceId == nil {
			t.Error("Expected device_id to be set in request, got nil")
		} else if *requestData.DeviceId != "test-device-789" {
			t.Errorf("Expected device_id 'test-device-789', got: %s", *requestData.DeviceId)
		}
	})

	t.Run("Capture SendFeatureFlagsOptions passes device_id when provided", func(t *testing.T) {
		var requestData FlagsRequestData
		received := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			switch {
			case r.URL.Path == "/flags" || r.URL.Path == "/flags/":
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &requestData); err != nil {
					t.Errorf("Failed to parse request body: %v", err)
				}
				close(received)
				w.Write([]byte(`{"featureFlags": {"test-flag": true}}`))
			case strings.HasPrefix(r.URL.Path, "/flags/definitions"):
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"flags":[]}`))
			default:
				t.Errorf("Unexpected request to %s", r.URL.Path)
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint:       server.URL,
			PersonalApiKey: "personal-key",
			BatchSize:      1,
			now:            mockTime,
		})
		defer client.Close()

		deviceId := "test-device-456"
		err := client.Enqueue(Capture{
			Event:      "test_event",
			DistinctId: "test_user",
			SendFeatureFlags: &SendFeatureFlagsOptions{
				DeviceId: &deviceId,
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		select {
		case <-received:
		case <-time.After(2 * time.Second):
			t.Fatal("Timed out waiting for flags request")
		}

		if requestData.DeviceId == nil {
			t.Error("Expected device_id to be set in request, got nil")
		} else if *requestData.DeviceId != "test-device-456" {
			t.Errorf("Expected device_id 'test-device-456', got: %s", *requestData.DeviceId)
		}
	})
}

func TestGetFeatureFlagPayloadWithNoPersonalApiKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			w.Write([]byte(fixture("test-flags-v3.json")))
		} else if !strings.HasPrefix(r.URL.Path, capturePath) {
			t.Errorf("client called an endpoint it shouldn't have: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint: server.URL,
		Logger:   testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m APIMessage) {},
			func(m APIMessage, e error) {},
		},
	})
	defer client.Close()

	// Test GetFeatureFlagPayload single scenario
	payload, err := client.GetFeatureFlagPayload(FeatureFlagPayload{
		Key:        "enabled-flag",
		DistinctId: "test-user",
	})

	if err != nil {
		t.Errorf("Expected no error, got: %v", err)
	}

	// Check that the flag payload is as expected (should match the value in the fixture)
	expectedPayload := "{\"foo\": 1}"
	if payload != expectedPayload {
		t.Errorf("Expected flag payload %v, got: %v", expectedPayload, payload)
	}

	// Test a bunch of GetFeatureFlagPayload scenarios
	tests := []struct {
		name          string
		flagConfig    FeatureFlagPayload
		mockResponse  string
		expectedValue string
		expectedError string
	}{
		{
			name: "Flag exists and there is a payload",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": true}, "featureFlagPayloads": {"test-flag": "{\"test\": 1}"}}`,
			expectedValue: "{\"test\": 1}",
		},
		{
			name: "Flag exists and payload object is not present",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": false}}`,
			expectedValue: "",
		},
		{
			name: "Flag exists and there is no payload",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": false}, "featureFlagPayloads": {}}`,
			expectedValue: "",
		},

		{
			name: "Flag doesn't exist",
			flagConfig: FeatureFlagPayload{
				Key:        "non-existent-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"other-flag": true}}`,
			expectedValue: "",
		},
		{
			name: "Empty response",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{}`,
			expectedValue: "",
		},
		{
			name: "Invalid JSON response",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{invalid-json}`,
			expectedError: "error parsing response from /flags/",
		},
		{
			name: "Non-200 status code",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  ``,
			expectedError: "unexpected status code from /flags/: 500",
		},
		{
			name: "With groups and properties",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
				Groups: Groups{
					"company": "test-company",
				},
				PersonProperties: Properties{
					"plan": "enterprise",
				},
				GroupProperties: map[string]Properties{
					"company": {
						"size": "large",
					},
				},
			},
			mockResponse:  `{"featureFlags": {"test-flag": "enterprise-variant"}, "featureFlagPayloads": {"test-flag": "{\"test\": 3}"}}`,
			expectedValue: "{\"test\": 3}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				// Check request method and path
				if r.Method != "POST" || r.URL.Path != "/flags/" {
					t.Errorf("Expected POST /flags/, got %s %s", r.Method, r.URL.Path)
				}

				// Check headers
				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("Expected Content-Type: application/json, got %s", r.Header.Get("Content-Type"))
				}
				if !strings.HasPrefix(r.Header.Get("User-Agent"), "posthog-go/") {
					t.Errorf("Unexpected User-Agent: %s", r.Header.Get("User-Agent"))
				}

				// Check request body
				body, _ := io.ReadAll(r.Body)
				var requestData FlagsRequestData
				json.Unmarshal(body, &requestData)
				if requestData.DistinctId != tt.flagConfig.DistinctId {
					t.Errorf("Expected distinctId %s, got %s", tt.flagConfig.DistinctId, requestData.DistinctId)
				}

				// Send mock response
				if tt.expectedError == "unexpected status code from /flags/: 500" {
					w.WriteHeader(http.StatusInternalServerError)
				} else {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte(tt.mockResponse))
				}
			}))
			defer server.Close()

			client, err := NewWithConfig("test-api-key", Config{Endpoint: server.URL})
			require.NoError(t, err)
			defer client.Close()
			tt.flagConfig.SendFeatureFlagEvents = Ptr(false)
			value, err := client.GetFeatureFlagPayload(tt.flagConfig)

			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing '%s', got '%v'", tt.expectedError, err)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if value != tt.expectedValue {
					t.Errorf("Expected value %v, got %v", tt.expectedValue, value)
				}
			}
		})
	}
}

func TestGetFeatureFlagWithNoPersonalApiKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			w.Write([]byte(fixture("test-flags-v3.json")))
		} else if !strings.HasPrefix(r.URL.Path, capturePath) {
			t.Errorf("client called an endpoint it shouldn't have: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	// Capture events via callback
	var capturedEvent *CaptureInApi
	var mu sync.Mutex
	eventCaptured := make(chan struct{}, 1)

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		BatchSize: 1, // Send immediately
		Logger:    testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m APIMessage) {
				if capture, ok := m.(CaptureInApi); ok {
					mu.Lock()
					capturedEvent = &capture
					mu.Unlock()
					select {
					case eventCaptured <- struct{}{}:
					default:
					}
				}
			},
			func(m APIMessage, e error) {},
		},
	})
	defer client.Close()

	// Test GetFeatureFlag single scenario
	flagValue, err := client.GetFeatureFlag(FeatureFlagPayload{
		Key:        "beta-feature",
		DistinctId: "test-user",
	})

	if err != nil {
		t.Errorf("Expected no error, got: %v", err)
	}

	// Check that the flag value is as expected (should match the value in the fixture)
	expectedValue := "decide-fallback-value"
	if flagValue != expectedValue {
		t.Errorf("Expected flag value %v, got: %v", expectedValue, flagValue)
	}

	// Wait for event to be captured
	select {
	case <-eventCaptured:
	case <-time.After(time.Second):
		t.Fatal("Timed out waiting for captured event")
	}

	mu.Lock()
	lastEvent := capturedEvent
	mu.Unlock()

	if lastEvent == nil || lastEvent.Event != "$feature_flag_called" {
		t.Errorf("Expected a $feature_flag_called event, got: %v", lastEvent)
	}

	// Check that the properties of the captured event match the response from /flags
	if lastEvent != nil {
		if lastEvent.Properties["$feature_flag"] != "beta-feature" {
			t.Errorf("Expected feature flag key 'beta-feature', got: %v", lastEvent.Properties["$feature_flag"])
		}
		if lastEvent.Properties["$feature_flag_response"] != expectedValue {
			t.Errorf("Expected feature flag response %v, got: %v", expectedValue, lastEvent.Properties["$feature_flag_response"])
		}
		if lastEvent.Properties["locally_evaluated"] != false {
			t.Errorf("Expected locally_evaluated to be false for remote evaluation, got: %v", lastEvent.Properties["locally_evaluated"])
		}
	}

	// Test a bunch of GetFeatureFlag scenarios
	tests := []struct {
		name          string
		flagConfig    FeatureFlagPayload
		mockResponse  string
		expectedValue interface{}
		expectedError string
	}{
		{
			name: "Flag exists and is true",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": true}}`,
			expectedValue: true,
		},
		{
			name: "Flag exists and is false",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": false}}`,
			expectedValue: false,
		},
		{
			name: "Flag exists with string value",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"test-flag": "variant-a"}}`,
			expectedValue: "variant-a",
		},
		{
			name: "Flag doesn't exist",
			flagConfig: FeatureFlagPayload{
				Key:        "non-existent-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{"featureFlags": {"other-flag": true}}`,
			expectedValue: false,
		},
		{
			name: "Empty response",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{}`,
			expectedValue: false,
		},
		{
			name: "Invalid JSON response",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  `{invalid-json}`,
			expectedError: "error parsing response from /flags/",
		},
		{
			name: "Non-200 status code",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
			},
			mockResponse:  ``,
			expectedError: "unexpected status code from /flags/: 500",
		},
		{
			name: "With groups and properties",
			flagConfig: FeatureFlagPayload{
				Key:        "test-flag",
				DistinctId: "user123",
				Groups: Groups{
					"company": "test-company",
				},
				PersonProperties: Properties{
					"plan": "enterprise",
				},
				GroupProperties: map[string]Properties{
					"company": {
						"size": "large",
					},
				},
			},
			mockResponse:  `{"featureFlags": {"test-flag": "enterprise-variant"}}`,
			expectedValue: "enterprise-variant",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				// Check request method and path
				if r.Method != "POST" || r.URL.Path != "/flags/" {
					t.Errorf("Expected POST /flags/, got %s %s", r.Method, r.URL.Path)
				}

				// Check headers
				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("Expected Content-Type: application/json, got %s", r.Header.Get("Content-Type"))
				}
				if !strings.HasPrefix(r.Header.Get("User-Agent"), "posthog-go/") {
					t.Errorf("Unexpected User-Agent: %s", r.Header.Get("User-Agent"))
				}

				// Check request body
				body, _ := io.ReadAll(r.Body)
				var requestData FlagsRequestData
				json.Unmarshal(body, &requestData)
				if requestData.DistinctId != tt.flagConfig.DistinctId {
					t.Errorf("Expected distinctId %s, got %s", tt.flagConfig.DistinctId, requestData.DistinctId)
				}

				// Send mock response
				if tt.expectedError == "unexpected status code from /flags/: 500" {
					w.WriteHeader(http.StatusInternalServerError)
				} else {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte(tt.mockResponse))
				}
			}))
			defer server.Close()

			client, err := NewWithConfig("test-api-key", Config{Endpoint: server.URL})
			require.NoError(t, err)
			defer client.Close()
			tt.flagConfig.SendFeatureFlagEvents = Ptr(false)
			value, err := client.GetFeatureFlag(tt.flagConfig)

			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing '%s', got '%v'", tt.expectedError, err)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if value != tt.expectedValue {
					t.Errorf("Expected value %v, got %v", tt.expectedValue, value)
				}
			}
		})
	}
}

func TestGetAllFeatureFlagsWithNoPersonalApiKey(t *testing.T) {
	tests := []struct {
		name          string
		flagConfig    FeatureFlagPayloadNoKey
		mockResponse  string
		expectedFlags map[string]interface{}
		expectedError string
	}{
		{
			name: "Multiple feature flags",
			flagConfig: FeatureFlagPayloadNoKey{
				DistinctId: "user123",
			},
			mockResponse: `{
				"featureFlags": {
					"flag1": true,
					"flag2": false,
					"flag3": "variant-a"
				}
			}`,
			expectedFlags: map[string]interface{}{
				"flag1": true,
				"flag2": false,
				"flag3": "variant-a",
			},
		},
		{
			name: "No feature flags",
			flagConfig: FeatureFlagPayloadNoKey{
				DistinctId: "user456",
			},
			mockResponse: `{
				"featureFlags": {}
			}`,
			expectedFlags: map[string]interface{}{},
		},
		{
			name: "Invalid JSON response",
			flagConfig: FeatureFlagPayloadNoKey{
				DistinctId: "user789",
			},
			mockResponse:  `{invalid-json}`,
			expectedError: "error parsing response from /flags/",
		},
		{
			name: "Non-200 status code",
			flagConfig: FeatureFlagPayloadNoKey{
				DistinctId: "user101",
			},
			mockResponse:  ``,
			expectedError: "unexpected status code from /flags/: 500",
		},
		{
			name: "With groups and properties",
			flagConfig: FeatureFlagPayloadNoKey{
				DistinctId: "user102",
				Groups: Groups{
					"company": "test-company",
				},
				PersonProperties: Properties{
					"plan": "enterprise",
				},
				GroupProperties: map[string]Properties{
					"company": {
						"size": "large",
					},
				},
			},
			mockResponse: `{
				"featureFlags": {
					"enterprise_flag": true,
					"company_size_flag": "large"
				}
			}`,
			expectedFlags: map[string]interface{}{
				"enterprise_flag":   true,
				"company_size_flag": "large",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveCaptureOK(w, r) {
					return
				}
				// Check request method and path
				if r.Method != "POST" || r.URL.Path != "/flags/" {
					t.Errorf("Expected POST /flags/, got %s %s", r.Method, r.URL.Path)
				}

				// Check headers
				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("Expected Content-Type: application/json, got %s", r.Header.Get("Content-Type"))
				}
				if !strings.HasPrefix(r.Header.Get("User-Agent"), "posthog-go/") {
					t.Errorf("Unexpected User-Agent: %s", r.Header.Get("User-Agent"))
				}

				// Check request body
				body, _ := io.ReadAll(r.Body)
				var requestData FlagsRequestData
				json.Unmarshal(body, &requestData)
				if requestData.DistinctId != tt.flagConfig.DistinctId {
					t.Errorf("Expected distinctId %s, got %s", tt.flagConfig.DistinctId, requestData.DistinctId)
				}

				// Send mock response
				if tt.expectedError == "unexpected status code from /flags/: 500" {
					w.WriteHeader(http.StatusInternalServerError)
				} else {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte(tt.mockResponse))
				}
			}))
			defer server.Close()

			client, err := NewWithConfig("test-api-key", Config{Endpoint: server.URL})
			require.NoError(t, err)
			defer client.Close()
			flags, err := client.GetAllFlags(tt.flagConfig)

			if tt.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("Expected error containing '%s', got '%v'", tt.expectedError, err)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if !reflect.DeepEqual(flags, tt.expectedFlags) {
					t.Errorf("Expected flags %v, got %v", tt.expectedFlags, flags)
				}
			}
		})
	}
}

func TestGetFeatureFlagPayloadWithPersonalKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			t.Error("expected local evaluations endpoint to be called")
			http.Error(w, "unexpected remote evaluation", http.StatusBadRequest)
			return
		}
		w.Write([]byte(fixture("test-api-feature-flag.json")))
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	payload, checkErr := client.GetFeatureFlagPayload(
		FeatureFlagPayload{
			Key:        "simpleFlag",
			DistinctId: "hey",
		},
	)

	expectedPayload := "{\"test\": 1}"

	if checkErr != nil || payload != expectedPayload {
		t.Errorf("expected payload %v, got %v", expectedPayload, payload)
	}
}

func TestGetFeatureFlagPayloadWithPersonalKey_LocalComputationFailure(t *testing.T) {
	apiCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if apiCalls == 0 && (r.URL.Path == "/flags" || r.URL.Path == "/flags/") {
			t.Error("expected local evaluations endpoint to be called first")
			http.Error(w, "unexpected request order", http.StatusBadRequest)
			return
		} else if apiCalls == 1 && strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			t.Error("expected flags endpoint to be called second")
			http.Error(w, "unexpected request order", http.StatusBadRequest)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			w.Write([]byte(fixture("test-api-feature-flag.json")))
		} else {
			w.Write([]byte(fixture("test-flags-v3.json")))
		}
		apiCalls++
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	payload, checkErr := client.GetFeatureFlagPayload(
		FeatureFlagPayload{
			Key:        "continuation-flag",
			DistinctId: "hey",
		},
	)
	if checkErr != nil {
		t.Error("expected no error, got", checkErr)
	}

	expectedPayload := "{\"foo\": \"bar\"}"

	if payload != expectedPayload {
		t.Errorf("expected payload %v, got %v", expectedPayload, payload)
	}
}

func TestSimpleFlagOld(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		w.Write([]byte(fixture("test-api-feature-flag.json")))
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	isEnabled, checkErr := client.IsFeatureEnabled(
		FeatureFlagPayload{
			Key:        "simpleFlag",
			DistinctId: "hey",
		},
	)

	if checkErr != nil || isEnabled != true {
		t.Errorf("simple flag with null rollout percentage should be on for everyone")
	}
}

func TestSimpleFlagCalculation(t *testing.T) {
	require.True(t, checkIfSimpleFlagEnabled("a", "b", 42))
	require.False(t, checkIfSimpleFlagEnabled("a", "b", 40))
}

func TestComplexFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			w.Write([]byte(fixture("test-flags-v3.json")))
		} else if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			w.Write([]byte(fixture("test-api-feature-flag.json")))
		} else {
			t.Errorf("client called an endpoint it shouldn't have")
		}
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	isEnabled, checkErr := client.IsFeatureEnabled(
		FeatureFlagPayload{
			Key:        "enabled-flag",
			DistinctId: "hey",
		},
	)

	if checkErr != nil || isEnabled != true {
		t.Errorf("flag listed in /flags/ response should be marked as enabled")
	}

	flagValue, valueErr := client.GetFeatureFlag(
		FeatureFlagPayload{
			Key:        "enabled-flag",
			DistinctId: "hey",
		},
	)

	if valueErr != nil || flagValue != true {
		t.Errorf("flag listed in /flags/ response should be true")
	}

	payload, valueErr := client.GetFeatureFlagPayload(
		FeatureFlagPayload{
			Key:        "enabled-flag",
			DistinctId: "hey",
		},
	)

	if valueErr != nil || payload != "{\"test\": 1}" {
		t.Errorf(`flag listed in /flags/ response should be "{\"test\": 1}"`)
	}
}

func TestMultiVariateFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			w.Write([]byte(fixture("test-flags-v3.json")))
		} else if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			w.Write([]byte("{}"))
		} else {
			t.Errorf("client called an endpoint it shouldn't have")
		}
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	isEnabled, checkErr := client.IsFeatureEnabled(
		FeatureFlagPayload{
			Key:        "multi-variate-flag",
			DistinctId: "hey",
		},
	)

	if checkErr != nil || isEnabled == false {
		t.Errorf("flag listed in /flags/ response should be marked as enabled")
	}

	flagValue, err := client.GetFeatureFlag(
		FeatureFlagPayload{
			Key:        "multi-variate-flag",
			DistinctId: "hey",
		},
	)

	if err != nil || flagValue != "hello" {
		t.Errorf("flag listed in /flags/ response should have value 'hello'")
	}

	payload, err := client.GetFeatureFlagPayload(
		FeatureFlagPayload{
			Key:        "multi-variate-flag",
			DistinctId: "hey",
		},
	)

	if err != nil || payload != `"this is the payload"` {
		t.Errorf("flag listed in /flags/ response should have value 'this is the payload'")
	}
}

func TestDisabledFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
			w.Write([]byte(fixture("test-flags-v3.json")))
		} else if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			w.Write([]byte("{}"))
		} else {
			t.Errorf("client called an endpoint it shouldn't have")
		}
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		PersonalApiKey: "some very secret key",
		Endpoint:       server.URL,
	})
	defer client.Close()

	isEnabled, checkErr := client.IsFeatureEnabled(
		FeatureFlagPayload{
			Key:        "disabled-flag",
			DistinctId: "hey",
		},
	)

	if checkErr != nil || isEnabled == true {
		t.Errorf("flag listed in /flags/ response should be marked as disabled")
	}

	flagValue, err := client.GetFeatureFlag(
		FeatureFlagPayload{
			Key:        "disabled-flag",
			DistinctId: "hey",
		},
	)

	if err != nil || flagValue != false {
		t.Errorf("flag listed in /flags/ response should have value 'false'")
	}

	payload, err := client.GetFeatureFlagPayload(
		FeatureFlagPayload{
			Key:        "disabled-flag",
			DistinctId: "hey",
		},
	)

	if err != nil || payload != "" {
		t.Errorf("flag listed in /flags/ response should have value ''")
	}
}

func TestCaptureSendFlags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		w.Write([]byte(fixture("test-api-feature-flag.json")))
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		Verbose:   true,
		Logger:    toLogger(t),
		BatchSize: 1,
		now:       mockTime,

		PersonalApiKey: "some very secret key",
	})
	defer client.Close()

	// Without this call client.Close hangs forever
	// Ref: https://github.com/PostHog/posthog-go/issues/28
	client.IsFeatureEnabled(
		FeatureFlagPayload{
			Key:        "simpleFlag",
			DistinctId: "hey",
		},
	)

	err := client.Enqueue(Capture{
		Event:            "Download",
		DistinctId:       "123456",
		SendFeatureFlags: SendFeatureFlags(true),
	})

	if err != nil {
		t.Fatal(err)
	}
}

func TestCaptureSendFeatureFlagsOptions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		w.Write([]byte(fixture("test-api-feature-flag.json")))
	}))
	defer server.Close()

	client, _ := NewWithConfig("Csyjlnlun3OzyNJAafdlv", Config{
		Endpoint:  server.URL,
		Verbose:   true,
		Logger:    toLogger(t),
		BatchSize: 1,
		now:       mockTime,

		PersonalApiKey: "some very secret key",
	})
	defer client.Close()

	// Test with SendFeatureFlagsOptions struct
	t.Run("SendFeatureFlagsOptions with PersonProperties", func(t *testing.T) {
		err := client.Enqueue(Capture{
			Event:      "test_event",
			DistinctId: "test_user",
			SendFeatureFlags: &SendFeatureFlagsOptions{
				PersonProperties: NewProperties().Set("plan", "premium"),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SendFeatureFlagsOptions with GroupProperties", func(t *testing.T) {
		err := client.Enqueue(Capture{
			Event:      "test_event",
			DistinctId: "test_user",
			SendFeatureFlags: &SendFeatureFlagsOptions{
				GroupProperties: map[string]Properties{
					"company": NewProperties().Set("name", "PostHog"),
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SendFeatureFlagsOptions with OnlyEvaluateLocally", func(t *testing.T) {
		err := client.Enqueue(Capture{
			Event:      "test_event",
			DistinctId: "test_user",
			SendFeatureFlags: &SendFeatureFlagsOptions{
				OnlyEvaluateLocally: true,
				PersonProperties:    NewProperties().Set("plan", "premium"),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SendFeatureFlags with nil should not crash", func(t *testing.T) {
		err := client.Enqueue(Capture{
			Event:            "test_event",
			DistinctId:       "test_user",
			SendFeatureFlags: nil,
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("SendFeatureFlags backwards compatibility with bool", func(t *testing.T) {
		err := client.Enqueue(Capture{
			Event:            "test_event",
			DistinctId:       "test_user",
			SendFeatureFlags: SendFeatureFlags(true),
		})
		if err != nil {
			t.Fatal(err)
		}

		err = client.Enqueue(Capture{
			Event:            "test_event",
			DistinctId:       "test_user",
			SendFeatureFlags: SendFeatureFlags(false),
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestSendFeatureFlagsHelperMethods(t *testing.T) {
	t.Run("shouldSendFeatureFlags with bool true", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: SendFeatureFlags(true)}
		if !capture.shouldSendFeatureFlags() {
			t.Error("Expected shouldSendFeatureFlags to return true for bool true")
		}
	})

	t.Run("shouldSendFeatureFlags with bool false", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: SendFeatureFlags(false)}
		if capture.shouldSendFeatureFlags() {
			t.Error("Expected shouldSendFeatureFlags to return false for bool false")
		}
	})

	t.Run("shouldSendFeatureFlags with nil", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: nil}
		if capture.shouldSendFeatureFlags() {
			t.Error("Expected shouldSendFeatureFlags to return false for nil")
		}
	})

	t.Run("shouldSendFeatureFlags with SendFeatureFlagsOptions", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: &SendFeatureFlagsOptions{}}
		if !capture.shouldSendFeatureFlags() {
			t.Error("Expected shouldSendFeatureFlags to return true for non-nil options")
		}
	})

	t.Run("getFeatureFlagsOptions with bool", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: SendFeatureFlags(true)}
		if capture.getFeatureFlagsOptions() != nil {
			t.Error("Expected getFeatureFlagsOptions to return nil for bool")
		}
	})

	t.Run("getFeatureFlagsOptions with SendFeatureFlagsOptions", func(t *testing.T) {
		opts := &SendFeatureFlagsOptions{OnlyEvaluateLocally: true}
		capture := Capture{SendFeatureFlags: opts}
		result := capture.getFeatureFlagsOptions()
		if result != opts {
			t.Error("Expected getFeatureFlagsOptions to return the same options")
		}
		if !result.OnlyEvaluateLocally {
			t.Error("Expected OnlyEvaluateLocally to be true")
		}
	})

	t.Run("getFeatureFlagsOptions with nil", func(t *testing.T) {
		capture := Capture{SendFeatureFlags: nil}
		if capture.getFeatureFlagsOptions() != nil {
			t.Error("Expected getFeatureFlagsOptions to return nil for nil")
		}
	})
}

func TestFeatureFlagQuotaLimits(t *testing.T) {
	t.Run("flags endpoint quota limited", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{
					"featureFlags": {"test-flag": true},
					"featureFlagPayloads": {"test-flag": "test-payload"},
					"quotaLimited": ["feature_flags"]
				}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			Endpoint: server.URL,
		})
		defer client.Close()

		// Test GetFeatureFlag
		value, err := client.GetFeatureFlag(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if value != false {
			t.Error("Expected false when quota limited, got", value)
		}

		// Test GetFeatureFlagPayload
		payload, err := client.GetFeatureFlagPayload(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if payload != "" {
			t.Error("Expected empty string when quota limited, got", payload)
		}

		// Test GetAllFlags
		flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if len(flags) != 0 {
			t.Error("Expected empty map when quota limited, got", flags)
		}
	})

	t.Run("local evaluation endpoint quota limited", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
				w.WriteHeader(http.StatusPaymentRequired)
				w.Write([]byte(`{
					"type": "quota_limited",
					"detail": "You have exceeded your feature flag request quota",
					"code": "payment_required"
				}`))
			} else if r.URL.Path == "/flags" || r.URL.Path == "/flags/" {
				// Mock the flags endpoint as well since it's used as fallback
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{
					"featureFlags": {},
					"featureFlagPayloads": {}
				}`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			PersonalApiKey: "test-personal-key",
			Endpoint:       server.URL,
		})
		defer client.Close()

		// Test GetFeatureFlag
		value, err := client.GetFeatureFlag(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if value != false {
			t.Error("Expected false when quota limited, got", value)
		}

		// Test GetFeatureFlagPayload
		payload, err := client.GetFeatureFlagPayload(FeatureFlagPayload{
			Key:        "test-flag",
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if payload != "" {
			t.Error("Expected empty string when quota limited, got", payload)
		}

		// Test GetAllFlags
		flags, err := client.GetAllFlags(FeatureFlagPayloadNoKey{
			DistinctId: "user123",
		})
		if err != nil {
			t.Error("Expected no error, got", err)
		}
		if len(flags) != 0 {
			t.Error("Expected empty map when quota limited, got", flags)
		}
	})
}

func TestClient_GetRemoteConfigPayload_IncludesTokenParameter(t *testing.T) {
	t.Run("includes project API key token in remote config URL", func(t *testing.T) {
		var remoteConfigCalled bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveCaptureOK(w, r) {
				return
			}
			// Handle the initial feature flag definitions request
			if strings.Contains(r.URL.Path, "/flags/definitions") {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"flags": [], "group_type_mapping": {}}`))
				return
			}

			// Handle the remote config request
			if strings.Contains(r.URL.Path, "/remote_config") {
				remoteConfigCalled = true

				// Verify the URL includes the token parameter
				expectedPath := "/api/projects/@current/feature_flags/test-flag/remote_config"
				if r.URL.Path != expectedPath {
					t.Errorf("Expected path %s, got %s", expectedPath, r.URL.Path)
				}

				// Verify the token parameter is present with the correct value
				token := r.URL.Query().Get("token")
				if token != "test-api-key" {
					t.Errorf("Expected token 'test-api-key', got '%s'", token)
				}

				// Verify Authorization header uses personal API key
				authHeader := r.Header.Get("Authorization")
				expectedAuth := "Bearer test-personal-key"
				if authHeader != expectedAuth {
					t.Errorf("Expected Authorization header '%s', got '%s'", expectedAuth, authHeader)
				}

				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`"{\"foo\": \"bar\",\"baz\": 42}"`))
			}
		}))
		defer server.Close()

		client, _ := NewWithConfig("test-api-key", Config{
			PersonalApiKey: "test-personal-key",
			Endpoint:       server.URL,
		})
		defer client.Close()

		payload, err := client.GetRemoteConfigPayload("test-flag")
		if err != nil {
			t.Error("Expected no error, got", err)
		}

		if !remoteConfigCalled {
			t.Error("Expected remote config endpoint to be called")
		}

		expected := `{"foo": "bar","baz": 42}`
		if payload != expected {
			t.Errorf("Expected payload '%s', got '%s'", expected, payload)
		}
	})
}

func TestRemoteConfigFlagKeyStaysInOnePathSegment(t *testing.T) {
	cases := []struct {
		key     string
		segment string
	}{
		{"test-flag", "test-flag"},
		{"a/b?c#d e", "a%2Fb%3Fc%23d%20e"},
		{"50%", "50%25"},
		{"a%2Fb", "a%252Fb"},
		{"café", "caf%C3%A9"},
		{"../../../users/@me/#", "..%2F..%2F..%2Fusers%2F@me%2F%23"},
	}

	for _, hostPath := range []string{"", "/posthog"} {
		for _, tc := range cases {
			t.Run(hostPath+"/"+tc.key, func(t *testing.T) {
				var requestURIs []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requestURIs = append(requestURIs, r.RequestURI)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`"ok"`))
				}))
				defer server.Close()

				c := &client{Config: Config{SecretKey: "phs_secret", Endpoint: server.URL + hostPath}, key: "test-api-key"}

				payload, err := c.makeRemoteConfigRequest(tc.key)
				require.NoError(t, err)
				require.Equal(t, "ok", payload)
				require.Equal(t, []string{
					hostPath + "/api/projects/@current/feature_flags/" + tc.segment + "/remote_config?token=test-api-key",
				}, requestURIs)
			})
		}
	}
}

func TestRemoteConfigRefusesEmptyAndDotFlagKeys(t *testing.T) {
	for _, hostPath := range []string{"", "/posthog"} {
		for _, key := range []string{"", ".", ".."} {
			t.Run(hostPath+"/"+key, func(t *testing.T) {
				var requestURIs []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requestURIs = append(requestURIs, r.RequestURI)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`"ok"`))
				}))
				defer server.Close()

				c := &client{Config: Config{SecretKey: "phs_secret", Endpoint: server.URL + hostPath}, key: "test-api-key"}

				payload, err := c.makeRemoteConfigRequest(key)
				require.Error(t, err)
				require.Empty(t, payload)
				require.Empty(t, requestURIs)

				payload, err = c.makeRemoteConfigRequest("test-flag")
				require.NoError(t, err)
				require.Equal(t, "ok", payload)
				require.Len(t, requestURIs, 1)
			})
		}
	}
}
