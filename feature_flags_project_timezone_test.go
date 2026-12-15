package posthog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const projectTimezoneDateFilter = `{"key": "signed_up_at", "type": "person", "operator": "is_date_before", "value": "2024-03-31"}`

func definitionsWithTimezone(timezoneField string, cohorts string, flags ...string) string {
	return `{"flags": [` + strings.Join(flags, ",") + `], "group_type_mapping": {"0": "company"}, "cohorts": ` + cohorts + timezoneField + `}`
}

func evalLocalFlag(t *testing.T, definitions, key string, groups Groups, personProperties Properties, groupProperties map[string]Properties) (interface{}, error) {
	t.Helper()
	poller := newDefinitionsPoller(t, definitions)
	state := poller.state.Load()
	flag, ok := state.flagsByKey[key]
	require.True(t, ok, "no definition for %s", key)
	return poller.computeFlagLocally(flag, "person-example", nil, groups, personProperties, groupProperties, nil, state.cohorts, state)
}

func TestLocalEvaluationReadsConfigV1DatesInProjectTimezone(t *testing.T) {
	cases := []struct {
		name      string
		timezone  string
		condition string
		property  string
		want      interface{}
	}{
		{name: "Europe/Oslo filter date", timezone: `, "timezone": "Europe/Oslo"`, condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: false},
		{name: "no timezone", timezone: "", condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: true},
		{name: "unresolvable timezone", timezone: `, "timezone": "Mars/Olympus_Mons"`, condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: true},
		{name: "null timezone", timezone: `, "timezone": null`, condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: true},
		{name: "numeric timezone", timezone: `, "timezone": 123`, condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: true},
		{name: "empty timezone", timezone: `, "timezone": ""`, condition: "2024-03-31", property: "2024-03-30T23:30:00Z", want: true},
		{name: "naive property date in Europe/Oslo", timezone: `, "timezone": "Europe/Oslo"`, condition: "2024-03-31T00:00:00Z", property: "2024-03-31T00:30:00", want: true},
		{name: "naive property date without timezone", timezone: "", condition: "2024-03-31T00:00:00Z", property: "2024-03-31T00:30:00", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flag := flagDefinition("launch-window", flagCondition(100,
				`{"key": "signed_up_at", "type": "person", "operator": "is_date_before", "value": "`+tc.condition+`"}`))
			definitions := definitionsWithTimezone(tc.timezone, `{}`, flag)
			got, err := evalLocalFlag(t, definitions, "launch-window", nil, Properties{"signed_up_at": tc.property}, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("Europe/Oslo property date compared with UTC filter", func(t *testing.T) {
		flag := flagDefinition("launch-window", flagCondition(100,
			`{"key": "signed_up_at", "type": "person", "operator": "is_date_before", "value": "2024-03-31T00:00:00Z"}`))
		definitions := definitionsWithTimezone(`,"timezone":"Europe/Oslo"`, `{}`, flag)
		got, err := evalLocalFlag(t, definitions, "launch-window", nil, Properties{"signed_up_at": "2024-03-31T00:30:00"}, nil)
		require.NoError(t, err)
		require.Equal(t, true, got)
	})
}

func matchDateInTimezone(t *testing.T, operator string, condition, property interface{}, loc *time.Location, now time.Time) (bool, error) {
	t.Helper()
	return matchPropertyWithKnownAbsentInContext(
		FlagProperty{Key: "joined_at", Type: "person", Operator: operator, Value: condition},
		Properties{"joined_at": property},
		nil,
		dateContext{location: loc, now: now},
	)
}

func TestDateCriteriaUseEffectiveTimezone(t *testing.T) {
	assert := require.New(t)
	oslo, err := time.LoadLocation("Europe/Oslo")
	assert.NoError(err)
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	assert.NoError(err)
	utc := time.UTC
	fixedNow, err := time.Parse(time.RFC3339, "2024-03-31T12:00:00Z")
	assert.NoError(err)

	type outcome struct {
		value  bool
		err    bool
		reason UnresolvedFlagReason
	}
	ok := func(value bool) outcome { return outcome{value: value} }
	inconclusive := func(reason UnresolvedFlagReason) outcome { return outcome{err: true, reason: reason} }

	rows := []struct {
		name      string
		operator  string
		condition interface{}
		property  interface{}
		now       time.Time
		loc       *time.Location
		want      outcome
	}{
		{name: "date filter in Oslo", operator: "is_date_before", condition: "2024-03-31", property: "2024-03-30T23:30:00Z", loc: oslo, want: ok(false)},
		{name: "date filter in UTC", operator: "is_date_before", condition: "2024-03-31", property: "2024-03-30T23:30:00Z", loc: utc, want: ok(true)},
		{name: "date after in Oslo", operator: "is_date_after", condition: "2024-03-31", property: "2024-03-30T23:30:00Z", loc: oslo, want: ok(true)},
		{name: "date after in UTC", operator: "is_date_after", condition: "2024-03-31", property: "2024-03-30T23:30:00Z", loc: utc, want: ok(false)},
		{name: "date and time filter in Oslo", operator: "is_date_after", condition: "2024-03-31 10:00:00", property: "2024-03-31T09:00:00Z", loc: oslo, want: ok(true)},
		{name: "date and time filter in UTC", operator: "is_date_after", condition: "2024-03-31 10:00:00", property: "2024-03-31T09:00:00Z", loc: utc, want: ok(false)},
		{name: "minute filter in Oslo", operator: "is_date_after", condition: "2024-03-31T10:00", property: "2024-03-31T09:00:00Z", loc: oslo, want: ok(true)},
		{name: "fractional filter in Oslo", operator: "is_date_after", condition: "2024-03-31 10:00:00.500", property: "2024-03-31T09:00:00Z", loc: oslo, want: ok(true)},
		{name: "filter with offset honors it", operator: "is_date_after", condition: "2024-03-31T10:00:00+02:00", property: "2024-03-31T09:00:00Z", loc: oslo, want: ok(true)},
		{name: "naive property in Oslo", operator: "is_date_before", condition: "2024-03-31T00:00:00Z", property: "2024-03-31 00:30:00", loc: oslo, want: ok(true)},
		{name: "naive property in UTC", operator: "is_date_before", condition: "2024-03-31T00:00:00Z", property: "2024-03-31 00:30:00", loc: utc, want: ok(false)},
		{name: "repeated wall clock uses earlier instant", operator: "is_date_after", condition: "2024-10-27 02:30:00", property: "2024-10-27T01:00:00Z", loc: oslo, want: ok(true)},
		{name: "repeated wall clock in UTC", operator: "is_date_after", condition: "2024-10-27 02:30:00", property: "2024-10-27T01:00:00Z", loc: utc, want: ok(false)},
		{name: "skipped wall clock filter is unsupported", operator: "is_date_before", condition: "2024-03-31 02:30:00", property: "2024-03-31T00:00:00Z", loc: oslo, want: inconclusive(UnresolvedFlagReasonUnsupportedDefinition)},
		{name: "skipped wall clock filter stays readable in UTC", operator: "is_date_before", condition: "2024-03-31 02:30:00", property: "2024-03-31T00:00:00Z", loc: utc, want: ok(true)},
		{name: "skipped wall clock property is missing context", operator: "is_date_before", condition: "2024-04-01", property: "2024-03-31 02:30:00", loc: oslo, want: inconclusive(UnresolvedFlagReasonMissingContext)},
		{name: "relative days in Oslo", operator: "is_date_after", condition: "-1d", property: "2024-03-30T12:30:00Z", now: fixedNow, loc: oslo, want: ok(false)},
		{name: "relative days in UTC", operator: "is_date_after", condition: "-1d", property: "2024-03-30T12:30:00Z", now: fixedNow, loc: utc, want: ok(true)},
		{name: "relative hours in Oslo", operator: "is_date_before", condition: "-13h", property: "2024-03-30T23:30:00Z", now: fixedNow, loc: oslo, want: ok(true)},
		{name: "relative hours in UTC", operator: "is_date_before", condition: "-13h", property: "2024-03-30T23:30:00Z", now: fixedNow, loc: utc, want: ok(false)},
		{name: "relative lookback into skipped wall clock", operator: "is_date_before", condition: "-12h", property: "2024-03-30T23:30:00Z", now: fixedNow, loc: oslo, want: inconclusive(UnresolvedFlagReasonUnsupportedDefinition)},
		{name: "relative lookback into skipped wall clock in UTC", operator: "is_date_before", condition: "-12h", property: "2024-03-30T23:30:00Z", now: fixedNow, loc: utc, want: ok(true)},
		{name: "relative months in Oslo", operator: "is_date_after", condition: "-1m", property: "2024-02-29T12:30:00Z", now: fixedNow, loc: oslo, want: ok(false)},
		{name: "relative months in UTC", operator: "is_date_after", condition: "-1m", property: "2024-02-29T12:30:00Z", now: fixedNow, loc: utc, want: ok(true)},
		{name: "invalid filter is unsupported", operator: "is_date_before", condition: "not-a-date", property: "2024-03-30T23:30:00Z", loc: oslo, want: inconclusive(UnresolvedFlagReasonUnsupportedDefinition)},
		{name: "invalid property is missing context", operator: "is_date_before", condition: "2024-03-31", property: "not-a-date", loc: oslo, want: inconclusive(UnresolvedFlagReasonMissingContext)},
		{name: "numeric property is missing context", operator: "is_date_before", condition: "2024-03-31", property: 1711839600, loc: oslo, want: inconclusive(UnresolvedFlagReasonMissingContext)},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			now := row.now
			if now.IsZero() {
				now = time.Date(2024, 3, 31, 12, 0, 0, 0, time.UTC)
			}
			got, err := matchDateInTimezone(t, row.operator, row.condition, row.property, row.loc, now)
			if row.want.err {
				assert.Error(err)
				reason, ok := unresolvedReasonOf(err)
				assert.True(ok, "expected an inconclusive reason, got %v", err)
				assert.Equal(row.want.reason, reason)
				assert.False(got)
				return
			}
			require.NoError(t, err)
			assert.Equal(row.want.value, got)
		})
	}

	t.Run("repeated wall clock relative lookback uses earlier instant", func(t *testing.T) {
		now, err := time.Parse(time.RFC3339, "2024-11-03T10:30:00Z")
		assert.NoError(err)
		got, err := matchDateInTimezone(t, "is_date_after", "1h", "2024-11-03T08:45:00Z", losAngeles, now)
		assert.NoError(err)
		assert.True(got)
		got, err = matchDateInTimezone(t, "is_date_before", "1h", "2024-11-03T09:00:00Z", losAngeles, now)
		assert.NoError(err)
		assert.False(got)
	})

	t.Run("relative lookback into spring-forward gap is inconclusive", func(t *testing.T) {
		now, err := time.Parse(time.RFC3339, "2024-03-10T10:30:00Z")
		assert.NoError(err)
		_, err = matchDateInTimezone(t, "is_date_after", "1h", "2024-03-10T09:30:00Z", losAngeles, now)
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
	})

	t.Run("skipped filter outranks omitted property", func(t *testing.T) {
		_, err := matchPropertyWithKnownAbsentInContext(
			FlagProperty{Key: "joined_at", Type: "person", Operator: "is_date_before", Value: "2024-03-31 02:30:00"},
			Properties{},
			nil,
			dateContext{location: oslo},
		)
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)

		_, err = matchPropertyWithKnownAbsentInContext(
			FlagProperty{Key: "joined_at", Type: "person", Operator: "is_date_before", Value: "2024-03-31 02:30:00"},
			Properties{},
			nil,
			dateContext{location: utc},
		)
		requireUnresolvedReason(t, err, UnresolvedFlagReasonMissingContext)
	})

	t.Run("known absent key resolves without parsing skipped filter", func(t *testing.T) {
		got, err := matchPropertyWithKnownAbsentInContext(
			FlagProperty{Key: "joined_at", Type: "person", Operator: "is_date_before", Value: "2024-03-31 02:30:00"},
			Properties{"joined_at": "2024-03-30T23:30:00Z"},
			propertyKeySet{"joined_at": {}},
			dateContext{location: oslo},
		)
		require.NoError(t, err)
		assert.False(got)
	})
}

func TestProjectTimezoneAppliesToEveryLocalFilterPath(t *testing.T) {
	require := require.New(t)

	dateFilter := `{"key": "signed_up_at", "type": "person", "operator": "is_date_before", "value": "2024-03-31"}`
	personProp := Properties{"signed_up_at": "2024-03-30T23:30:00Z"}
	cohorts := `{"7": {"type": "AND", "values": [` + dateFilter + `]}}`

	flags := []string{
		flagDefinition("person-filter", flagCondition(100, dateFilter)),
		flagDefinition("cohort-filter", flagCondition(100, `{"key": "id", "type": "cohort", "value": 7}`)),
		`{"key": "group-filter", "active": true, "filters": {"aggregation_group_type_index": 0, "groups": [` +
			flagCondition(100, `{"key": "signed_up_at", "type": "group", "group_type_index": 0, "operator": "is_date_before", "value": "2024-03-31"}`) + `]}}`,
		`{"key": "group-flag-person-condition", "active": true, "filters": {"aggregation_group_type_index": 0, "groups": [
			{"properties": [` + dateFilter + `], "rollout_percentage": 100, "aggregation_group_type_index": null}
		]}}`,
		flagDefinition("dependency", flagCondition(100, flagDependencyFilter("person-filter", true, "person-filter"))),
	}

	runAll := func(t *testing.T, timezone string) map[string]interface{} {
		definitions := definitionsWithTimezone(timezone, cohorts, flags...)
		results := map[string]interface{}{}
		for name, eval := range map[string]func() (interface{}, error){
			"person-filter": func() (interface{}, error) {
				return evalLocalFlag(t, definitions, "person-filter", nil, personProp, nil)
			},
			"cohort-filter": func() (interface{}, error) {
				return evalLocalFlag(t, definitions, "cohort-filter", nil, personProp, nil)
			},
			"group-filter": func() (interface{}, error) {
				return evalLocalFlag(t, definitions, "group-filter",
					Groups{"company": "acme"},
					personProp,
					map[string]Properties{"company": personProp})
			},
			"group-flag-person-condition": func() (interface{}, error) {
				return evalLocalFlag(t, definitions, "group-flag-person-condition", nil, personProp, nil)
			},
			"dependency": func() (interface{}, error) {
				return evalLocalFlag(t, definitions, "dependency", nil, personProp, nil)
			},
		} {
			got, err := eval()
			require.NoError(err, name)
			results[name] = got
		}
		return results
	}

	oslo := runAll(t, `, "timezone": "Europe/Oslo"`)
	for name, got := range oslo {
		require.Equal(false, got, "Oslo %s", name)
	}
	utc := runAll(t, "")
	for name, got := range utc {
		require.Equal(true, got, "UTC %s", name)
	}
}

func TestProjectTimezoneTravelsWithCachedDefinitions(t *testing.T) {
	require := require.New(t)
	body := definitionsWithTimezone(`,"timezone":"Europe/Oslo"`, `{}`,
		flagDefinition("launch-window", flagCondition(100, projectTimezoneDateFilter)))
	server, requests := definitionsServer(t, serveDefinitions(body))

	leaderProvider := &fakeFlagDefinitionCache{shouldFetch: true}
	leader := newCachingTestPoller(t, server.URL, leaderProvider)
	leader.fetchNewFeatureFlags()
	require.Equal(1, requests())

	_, _, _, published := leaderProvider.calls()
	require.Len(published, 1)
	require.JSONEq(body, string(published[0]))
	require.Contains(string(published[0]), `"timezone":"Europe/Oslo"`)

	value, local, err := leader.GetFeatureFlag(FeatureFlagPayload{
		Key:                 "launch-window",
		DistinctId:          "person-example",
		PersonProperties:    Properties{"signed_up_at": "2024-03-30T23:30:00Z"},
		OnlyEvaluateLocally: true,
	})
	require.NoError(err)
	require.True(local)
	require.Equal(false, value)

	followerProvider := &fakeFlagDefinitionCache{shouldFetch: false, cached: published[0]}
	follower := newCachingTestPoller(t, server.URL, followerProvider)
	follower.fetchNewFeatureFlags()
	require.Equal(1, requests(), "a follower must not call the definitions API")

	value, local, err = follower.GetFeatureFlag(FeatureFlagPayload{
		Key:                 "launch-window",
		DistinctId:          "person-example",
		PersonProperties:    Properties{"signed_up_at": "2024-03-30T23:30:00Z"},
		OnlyEvaluateLocally: true,
	})
	require.NoError(err)
	require.True(local)
	require.Equal(false, value)

	t.Run("cached snapshot without timezone reads UTC", func(t *testing.T) {
		withoutTimezone := definitionsWithTimezone("", `{}`,
			flagDefinition("launch-window", flagCondition(100, projectTimezoneDateFilter)))
		provider := &fakeFlagDefinitionCache{shouldFetch: false, cached: json.RawMessage(withoutTimezone)}
		poller := newCachingTestPoller(t, server.URL, provider)
		poller.fetchNewFeatureFlags()
		value, local, err := poller.GetFeatureFlag(FeatureFlagPayload{
			Key:                 "launch-window",
			DistinctId:          "person-example",
			PersonProperties:    Properties{"signed_up_at": "2024-03-30T23:30:00Z"},
			OnlyEvaluateLocally: true,
		})
		require.NoError(err)
		require.True(local)
		require.Equal(true, value)
		require.Equal(time.UTC, poller.state.Load().projectLocation)
	})
}

func TestProjectTimezoneSurvivesUnmodifiedAndFailedRefreshes(t *testing.T) {
	require := require.New(t)
	body := definitionsWithTimezone(`,"timezone":"Europe/Oslo"`, `{}`,
		flagDefinition("launch-window", flagCondition(100, projectTimezoneDateFilter)))

	var mu sync.Mutex
	status := http.StatusOK
	etag := `"current"`
	server, _ := definitionsServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentStatus, currentEtag := status, etag
		mu.Unlock()
		switch currentStatus {
		case http.StatusNotModified:
			w.Header().Set("ETag", currentEtag)
			w.WriteHeader(http.StatusNotModified)
		case http.StatusServiceUnavailable:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("ETag", currentEtag)
			_, _ = w.Write([]byte(body))
		}
	})

	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	poller := newCachingTestPoller(t, server.URL, provider)
	poller.fetchNewFeatureFlags()

	value, local, err := poller.GetFeatureFlag(FeatureFlagPayload{
		Key: "launch-window", DistinctId: "person-example",
		PersonProperties: Properties{"signed_up_at": "2024-03-30T23:30:00Z"}, OnlyEvaluateLocally: true,
	})
	require.NoError(err)
	require.True(local)
	require.Equal(false, value)

	for _, testCase := range []struct {
		name   string
		status int
	}{
		{name: "304 Not Modified", status: http.StatusNotModified},
		{name: "503 Service Unavailable", status: http.StatusServiceUnavailable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			mu.Lock()
			status = testCase.status
			mu.Unlock()
			poller.fetchNewFeatureFlags()

			value, local, err := poller.GetFeatureFlag(FeatureFlagPayload{
				Key: "launch-window", DistinctId: "person-example",
				PersonProperties: Properties{"signed_up_at": "2024-03-30T23:30:00Z"}, OnlyEvaluateLocally: true,
			})
			require.NoError(err)
			require.True(local)
			require.Equal(false, value, "timezone must stay paired with preserved definitions")
		})
	}
}

func TestProjectTimezoneChangeAloneReplacesSnapshot(t *testing.T) {
	require := require.New(t)
	flag := flagDefinition("launch-window", flagCondition(100, projectTimezoneDateFilter))
	utcBody := definitionsWithTimezone(`,"timezone":"UTC"`, `{}`, flag)
	osloBody := definitionsWithTimezone(`,"timezone":"Europe/Oslo"`, `{}`, flag)

	var mu sync.Mutex
	current := utcBody
	server, _ := definitionsServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := current
		mu.Unlock()
		_, _ = w.Write([]byte(body))
	})
	provider := &fakeFlagDefinitionCache{shouldFetch: true}
	poller := newCachingTestPoller(t, server.URL, provider)

	evaluate := func() interface{} {
		value, local, err := poller.GetFeatureFlag(FeatureFlagPayload{
			Key: "launch-window", DistinctId: "person-example",
			PersonProperties: Properties{"signed_up_at": "2024-03-30T23:30:00Z"}, OnlyEvaluateLocally: true,
		})
		require.NoError(err)
		require.True(local)
		return value
	}

	poller.fetchNewFeatureFlags()
	require.Equal(true, evaluate())

	mu.Lock()
	current = osloBody
	mu.Unlock()
	poller.fetchNewFeatureFlags()
	require.Equal(false, evaluate())
}

func TestProjectTimezoneMalformedValuesDoNotFailLoad(t *testing.T) {
	require := require.New(t)
	flag := flagDefinition("launch-window", flagCondition(100, projectTimezoneDateFilter))
	for name, timezoneField := range map[string]string{
		"missing":      "",
		"null":         `, "timezone": null`,
		"number":       `, "timezone": 7`,
		"boolean":      `, "timezone": true`,
		"empty":        `, "timezone": ""`,
		"array":        `, "timezone": ["Europe/Oslo"]`,
		"object":       `, "timezone": {"name": "Europe/Oslo"}`,
		"unresolvable": `, "timezone": "Mars/Olympus_Mons"`,
		"whitespace":   `, "timezone": " Europe/Oslo "`,
	} {
		t.Run(name, func(t *testing.T) {
			definitions := definitionsWithTimezone(timezoneField, `{}`, flag)
			poller := newDefinitionsPoller(t, definitions)
			state := poller.state.Load()
			require.NotNil(state)
			require.Equal(time.UTC, state.projectLocation)
			got, err := evalLocalFlag(t, definitions, "launch-window", nil,
				Properties{"signed_up_at": "2024-03-30T23:30:00Z"}, nil)
			require.NoError(err)
			require.Equal(true, got)
		})
	}
}

func TestProjectTimezoneHelperResolvesKnownAndUnknownLocations(t *testing.T) {
	require := require.New(t)
	for _, raw := range []string{`"Europe/Oslo"`, `"UTC"`, `"America/Los_Angeles"`} {
		loc := parseProjectTimezone(json.RawMessage(raw))
		require.NotNil(loc)
	}
	require.Equal(time.UTC, parseProjectTimezone(nil))
	require.Equal(time.UTC, parseProjectTimezone(json.RawMessage(`"Local"`)))
	require.Equal(time.UTC, parseProjectTimezone(json.RawMessage(`"Not/AZone"`)))
	require.Equal(time.UTC, parseProjectTimezone(json.RawMessage(`42`)))
}

func TestProjectTimezoneEvaluatesRelativeDatesThroughClient(t *testing.T) {
	require := require.New(t)
	flag := flagDefinition("recent-signup", flagCondition(100,
		`{"key": "signed_up_at", "type": "person", "operator": "is_date_after", "value": "-7d"}`))
	body := definitionsWithTimezone(`,"timezone":"Europe/Oslo"`, `{}`, flag)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveCaptureOK(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/flags/definitions") {
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := NewWithConfig("phc_test", Config{
		Endpoint:  server.URL,
		SecretKey: "phs_test",
	})
	require.NoError(err)
	defer client.Close()

	now := time.Now().In(time.UTC)
	recent := now.Add(-24 * time.Hour).Format(time.RFC3339)
	old := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)

	value, err := client.GetFeatureFlag(FeatureFlagPayload{
		Key: "recent-signup", DistinctId: "person-example",
		PersonProperties:    Properties{"signed_up_at": recent},
		OnlyEvaluateLocally: true, SendFeatureFlagEvents: Ptr(false),
	})
	require.NoError(err)
	require.Equal(true, value)

	value, err = client.GetFeatureFlag(FeatureFlagPayload{
		Key: "recent-signup", DistinctId: "person-example",
		PersonProperties:    Properties{"signed_up_at": old},
		OnlyEvaluateLocally: true, SendFeatureFlagEvents: Ptr(false),
	})
	require.NoError(err)
	require.Equal(false, value)
}

func TestProjectTimezoneExampleAcceptanceDocument(t *testing.T) {
	require := require.New(t)
	definitions := `{"flags":[{"id":1,"key":"launch-window","active":true,"filters":{"groups":[{"properties":[{"key":"signed_up_at","type":"person","operator":"is_date_before","value":"2024-03-31"}],"rollout_percentage":100}]}}],"group_type_mapping":{},"cohorts":{},"timezone":"Europe/Oslo"}`
	got, err := evalLocalFlag(t, definitions, "launch-window", nil, Properties{"signed_up_at": "2024-03-30T23:30:00Z"}, nil)
	require.NoError(err)
	require.Equal(false, got)
}
