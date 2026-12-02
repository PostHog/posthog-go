package posthog

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Groups maps a group type to a string key, so the empty string is the only
// unusable group key a caller can pass. It counts as no group key.

func TestGroupFlagWithEmptyGroupKeyIsFalse(t *testing.T) {
	t.Parallel()
	emptyKey := Groups{"company": ""}
	for _, localOnly := range []bool{true, false} {
		localOnly := localOnly
		t.Run("local only "+strconv.FormatBool(localOnly), func(t *testing.T) {
			t.Parallel()
			client, capture, remoteCalls := newUnresolvedFlagsClient(t, companyCheckoutDefinitions(false), remoteCheckoutEnabled)
			payload := FeatureFlagPayload{Key: "checkout", DistinctId: "user-123", Groups: emptyKey, OnlyEvaluateLocally: localOnly}

			value, err := client.GetFeatureFlag(payload)
			require.NoError(t, err)
			require.Equal(t, false, value)
			require.Empty(t, flagCalledError(t, client, capture, "checkout"))

			enabled, err := client.IsFeatureEnabled(payload)
			require.NoError(t, err)
			require.Equal(t, false, enabled)

			all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user-123", Groups: emptyKey, OnlyEvaluateLocally: localOnly})
			require.NoError(t, err)
			require.Equal(t, map[string]interface{}{"checkout": false}, all)

			snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: emptyKey, OnlyEvaluateLocally: localOnly})
			require.NoError(t, err)
			require.Empty(t, snapshot.UnresolvedFlags())
			require.Equal(t, false, snapshot.GetFlag("checkout"))

			require.Zero(t, remoteCalls.Load())
		})
	}
}

// An empty group key is no group key even when the group's properties are supplied.
func TestGroupFlagWithEmptyGroupKeyAndGroupPropertiesIsFalse(t *testing.T) {
	t.Parallel()
	definitions := companyCheckoutDefinitions(false, `{"key": "plan", "type": "group", "group_type_index": 0, "operator": "exact", "value": "pro"}`)
	client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteCheckoutEnabled)

	snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
		DistinctId:      "user-123",
		Groups:          Groups{"company": ""},
		GroupProperties: map[string]Properties{"company": {"plan": "pro"}},
	})
	require.NoError(t, err)
	require.Empty(t, snapshot.UnresolvedFlags())
	require.Equal(t, false, snapshot.GetFlag("checkout"))
	require.Zero(t, remoteCalls.Load())
}

func TestMixedTargetingSkipsGroupConditionWithEmptyGroupKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		groupProperties map[string]Properties
		email           string
		want            interface{}
	}{
		{"person condition matches", nil, "test@example.com", true},
		{"person condition fails", nil, "nope@example.com", false},
		{"matching group properties do not match the group condition", map[string]Properties{"company": {"plan": "enterprise"}}, "nope@example.com", false},
		{"person condition matches with group properties", map[string]Properties{"company": {"plan": "enterprise"}}, "test@example.com", true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var decideCalls atomic.Int32
			server := newMixedTargetingServer(t, mixedTargetingFlagJSON, &decideCalls)
			t.Cleanup(server.Close)
			client, err := NewWithConfig("test-api-key", Config{PersonalApiKey: "test-personal-key", Endpoint: server.URL})
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })

			result, err := client.GetFeatureFlag(FeatureFlagPayload{
				Key:              "mixed-flag",
				DistinctId:       "test-distinct-id",
				Groups:           Groups{"company": ""},
				PersonProperties: Properties{"email": tt.email},
				GroupProperties:  tt.groupProperties,
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, result)
			require.Zero(t, decideCalls.Load(), "expected no fallback to /flags")
		})
	}
}

func TestGroupDependencyWithEmptyGroupKeyIsFalse(t *testing.T) {
	t.Parallel()
	orgParent := orgFlagDefinition("org-parent", flagCondition(100))
	personChild := flagDefinition("person-child", flagCondition(100, flagDependencyFilter("org-parent", true, "org-parent")))
	personChildExpectsFalse := flagDefinition("person-child-expects-false", flagCondition(100, flagDependencyFilter("org-parent", false, "org-parent")))
	client, _, remoteCalls := newUnresolvedFlagsClient(t, knownAbsentDefinitions(orgParent, personChild, personChildExpectsFalse), remoteNoFlags)

	snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: Groups{"organization": ""}})
	require.NoError(t, err)
	require.Empty(t, snapshot.UnresolvedFlags())
	require.Equal(t, false, snapshot.GetFlag("org-parent"))
	require.Equal(t, false, snapshot.GetFlag("person-child"))
	require.Equal(t, true, snapshot.GetFlag("person-child-expects-false"))
	require.Zero(t, remoteCalls.Load())
}

func TestCaptureSendFeatureFlagsResolvesGroupFlagWithEmptyGroupKeyAsFalse(t *testing.T) {
	t.Parallel()
	var decideCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/flags/definitions"):
			w.Write([]byte(companyCheckoutDefinitions(false)))
		case r.URL.Path == "/flags" || r.URL.Path == "/flags/":
			decideCalls.Add(1)
			w.Write([]byte(`{"featureFlags": {"checkout": "server-value"}}`))
		}
	}))
	t.Cleanup(server.Close)
	client, capture, _ := newEvalClient(t, server, func(c *Config) { c.PersonalApiKey = "personal-key" })
	waitForFlagDefinitions(t, client)

	require.NoError(t, client.Enqueue(Capture{Event: "test_event", DistinctId: "distinct-id", Groups: Groups{"company": ""}, SendFeatureFlags: SendFeatureFlags(true)}))
	event := capture.waitForEvent(captureLocalEvalWaitTimeout)
	require.NotNil(t, event, "timed out waiting for captured event")
	require.Equal(t, false, event.Properties["$feature/checkout"])
	require.Zero(t, decideCalls.Load())
}

// A usable group key keeps its existing evaluation. TestMixedTargetingRolloutBucketing
// covers its bucketing.
func TestGroupFlagWithUsableGroupKeyIsUnchanged(t *testing.T) {
	t.Parallel()
	needsPlan := `{"key": "plan", "type": "group", "group_type_index": 0, "operator": "exact", "value": "pro"}`
	tests := []struct {
		name        string
		definitions string
		groups      Groups
		want        interface{}
		wantReason  UnresolvedFlagReason
	}{
		{"string key", companyCheckoutDefinitions(false), Groups{"company": "acme"}, true, ""},
		{"numeric string key", companyCheckoutDefinitions(false), Groups{"company": "0"}, true, ""},
		{"usable key without the needed group properties", companyCheckoutDefinitions(false, needsPlan), Groups{"company": "acme"}, nil, UnresolvedFlagReasonMissingContext},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client, _, remoteCalls := newUnresolvedFlagsClient(t, tt.definitions, remoteNoFlags)
			snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: tt.groups, OnlyEvaluateLocally: true})
			require.NoError(t, err)
			require.Equal(t, tt.want, snapshot.GetFlag("checkout"))
			if tt.wantReason == "" {
				require.Empty(t, snapshot.UnresolvedFlags())
			} else {
				require.Equal(t, map[string]UnresolvedFlagReason{"checkout": tt.wantReason}, snapshot.UnresolvedFlags())
			}
			require.Zero(t, remoteCalls.Load())
		})
	}
}

// companyFlagWithConditions defines "checkout", aggregated by company, with the given conditions,
// and "dependent", a person flag that requires "checkout" to be true.
func companyFlagWithConditions(holdout string, conditions ...string) string {
	if holdout != "" {
		holdout = `"holdout": ` + holdout + `, `
	}
	return `{"flags": [
		{"key": "checkout", "active": true, "filters": {"aggregation_group_type_index": 0, ` + holdout + `"groups": [` + strings.Join(conditions, ",") + `]}},
		` + flagDefinition("dependent", flagCondition(100, flagDependencyFilter("checkout", true, "checkout"))) + `
	], "group_type_mapping": {"0": "company"}, "cohorts": {}}`
}

const (
	explicitPersonConditionPlanPro = `{"aggregation_group_type_index": null, "properties": [{"key": "plan", "type": "person", "operator": "exact", "value": "pro"}], "rollout_percentage": 100}`
	companyConditionForEveryone    = `{"properties": [], "rollout_percentage": 100}`
)

// A condition with "aggregation_group_type_index": null targets the person, even on a flag
// aggregated by a group. Only conditions on a group without a usable key are skipped.
func TestGroupFlagWithoutGroupKeyEvaluatesPersonConditions(t *testing.T) {
	t.Parallel()
	for name, definitions := range map[string]string{
		"person condition only":                             companyFlagWithConditions("", explicitPersonConditionPlanPro),
		"skipped group condition before a person condition": companyFlagWithConditions("", companyConditionForEveryone, explicitPersonConditionPlanPro),
	} {
		definitions := definitions
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, groups := range []Groups{nil, {"company": ""}} {
				for _, plan := range []string{"pro", "free"} {
					want := plan == "pro"
					client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteCheckoutEnabled)
					person := Properties{"plan": plan}

					snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: groups, PersonProperties: person})
					require.NoError(t, err)
					require.Empty(t, snapshot.UnresolvedFlags())
					require.Equal(t, want, snapshot.GetFlag("checkout"), "groups %v plan %s", groups, plan)
					require.Equal(t, want, snapshot.GetFlag("dependent"), "groups %v plan %s", groups, plan)

					value, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "checkout", DistinctId: "user-123", Groups: groups, PersonProperties: person})
					require.NoError(t, err)
					require.Equal(t, want, value)
					require.Zero(t, remoteCalls.Load())
				}
			}
		})
	}
}

// On a group flag, a person condition buckets on the supplied device id rather than being
// skipped as if the device id were missing.
func TestDeviceBucketedGroupFlagPersonConditionUsesSuppliedDeviceID(t *testing.T) {
	t.Parallel()
	deviceCheckout := func(earlyExit bool, conditions ...string) string {
		return `{"flags": [{"key": "checkout", "active": true, "bucketing_identifier": "device_id", "filters": {"aggregation_group_type_index": 0, "early_exit": ` +
			strconv.FormatBool(earlyExit) + `, "groups": [` + strings.Join(conditions, ",") + `]}}], "group_type_mapping": {"0": "company"}, "cohorts": {}}`
	}
	personCondition := func(rollout int) string {
		return `{"aggregation_group_type_index": null, "properties": [], "rollout_percentage": ` + strconv.Itoa(rollout) + `}`
	}
	tests := map[string]struct {
		definitions string
		deviceId    string
		want        interface{}
	}{
		// "device-1" hashes inside a 50% rollout of "checkout"; "user-123" and "device-4" hash outside it.
		"excluded by an early-exit person condition": {deviceCheckout(true, personCondition(0), companyConditionForEveryone), "device-1", false},
		"device id inside the rollout":               {deviceCheckout(false, personCondition(50)), "device-1", true},
		"device id outside the rollout":              {deviceCheckout(false, personCondition(50)), "device-4", false},
	}
	for name, tt := range tests {
		tt := tt
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, _, remoteCalls := newUnresolvedFlagsClient(t, tt.definitions, remoteNoFlags)
			value, err := client.GetFeatureFlag(FeatureFlagPayload{
				Key:                 "checkout",
				DistinctId:          "user-123",
				DeviceId:            stringPtr(tt.deviceId),
				Groups:              Groups{"company": "acme"},
				OnlyEvaluateLocally: true,
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, value)
			require.Zero(t, remoteCalls.Load())
		})
	}
}

// With a usable group key, a person condition on a group flag still reads person properties.
func TestGroupFlagWithGroupKeyEvaluatesPersonConditionOnPersonProperties(t *testing.T) {
	t.Parallel()
	client, _, remoteCalls := newUnresolvedFlagsClient(t, companyFlagWithConditions("", explicitPersonConditionPlanPro), remoteCheckoutEnabled)
	for _, plan := range []string{"pro", "free"} {
		snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
			DistinctId:       "user-123",
			Groups:           Groups{"company": "acme"},
			PersonProperties: Properties{"plan": plan},
			GroupProperties:  map[string]Properties{"company": {"plan": "pro"}},
		})
		require.NoError(t, err)
		require.Empty(t, snapshot.UnresolvedFlags())
		require.Equal(t, plan == "pro", snapshot.GetFlag("checkout"), plan)
	}
	require.Zero(t, remoteCalls.Load())
}

// With only conditions on the missing group, the flag is false.
func TestGroupFlagWithOnlyGroupConditionsWithoutGroupKeyIsFalse(t *testing.T) {
	t.Parallel()
	client, _, remoteCalls := newUnresolvedFlagsClient(t, companyFlagWithConditions("", companyConditionForEveryone), remoteCheckoutEnabled)
	for _, groups := range []Groups{nil, {"company": ""}} {
		snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: groups, PersonProperties: Properties{"plan": "pro"}})
		require.NoError(t, err)
		require.Empty(t, snapshot.UnresolvedFlags())
		require.Equal(t, false, snapshot.GetFlag("checkout"))
		require.Equal(t, false, snapshot.GetFlag("dependent"))
	}
	require.Zero(t, remoteCalls.Load())
}

// The flags service hashes the flag-level group key for the holdout before any condition,
// so a holdout that excludes anyone can't be decided without that key.
func TestGroupFlagHoldoutWithoutGroupKeyIsMissingContext(t *testing.T) {
	t.Parallel()
	const holdout50 = `{"id": 7, "exclusion_percentage": 50}`
	for name, definitions := range map[string]string{
		"group condition":  companyFlagWithConditions(holdout50, companyConditionForEveryone),
		"person condition": companyFlagWithConditions(holdout50, explicitPersonConditionPlanPro),
	} {
		definitions := definitions
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, groups := range []Groups{nil, {"company": ""}} {
				client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteCheckoutEnabled)
				person := Properties{"plan": "pro"}

				snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: groups, PersonProperties: person, OnlyEvaluateLocally: true})
				require.NoError(t, err)
				require.Equal(t, map[string]UnresolvedFlagReason{
					"checkout":  UnresolvedFlagReasonMissingContext,
					"dependent": UnresolvedFlagReasonUnresolvedDependency,
				}, snapshot.UnresolvedFlags())
				require.Zero(t, remoteCalls.Load())

				value, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "checkout", DistinctId: "user-123", Groups: groups, PersonProperties: person})
				require.NoError(t, err)
				require.Equal(t, true, value)
				require.Equal(t, int32(1), remoteCalls.Load())
			}
		})
	}

	t.Run("usable group key", func(t *testing.T) {
		t.Parallel()
		client, _, remoteCalls := newUnresolvedFlagsClient(t, companyFlagWithConditions(holdout50, companyConditionForEveryone), remoteNoFlags)
		for _, company := range []string{"acme", "globex", "initech", "umbrella"} {
			var want interface{} = true
			if holdoutHash(company) <= 0.5 {
				want = "holdout-7"
			}
			snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: Groups{"company": company}, OnlyEvaluateLocally: true})
			require.NoError(t, err)
			require.Empty(t, snapshot.UnresolvedFlags())
			require.Equal(t, want, snapshot.GetFlag("checkout"), company)
		}
		require.Zero(t, remoteCalls.Load())
	})

	t.Run("holdout excluding no one", func(t *testing.T) {
		t.Parallel()
		client, _, remoteCalls := newUnresolvedFlagsClient(t,
			companyFlagWithConditions(`{"id": 7, "exclusion_percentage": 0}`, companyConditionForEveryone), remoteCheckoutEnabled)
		for _, groups := range []Groups{nil, {"company": ""}} {
			snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123", Groups: groups})
			require.NoError(t, err)
			require.Empty(t, snapshot.UnresolvedFlags())
			require.Equal(t, false, snapshot.GetFlag("checkout"))
		}
		require.Zero(t, remoteCalls.Load())
	})
}

// A 304 with a new ETag keeps the person conditions decoded from the 200.
func TestFetchNewFeatureFlags_304PreservesPersonConditions(t *testing.T) {
	t.Parallel()
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.Header().Set("ETag", `"etag-`+strconv.Itoa(requestCount)+`"`)
		if requestCount == 1 {
			w.Write([]byte(companyFlagWithConditions("", explicitPersonConditionPlanPro)))
			return
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)

	poller := newTestPoller(t, server.URL)
	for fetch := 1; fetch <= 2; fetch++ {
		require.NoError(t, poller.fetchNewFeatureFlags())
		state := poller.state.Load()
		require.Equal(t, `"etag-`+strconv.Itoa(fetch)+`"`, state.flagsEtag)
		require.Nil(t, state.conditionAggregation(state.flagsByKey["checkout"], 0), "fetch %d", fetch)
	}
}
