package posthog

import (
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

const rulesV2FixtureDir = "testdata/feature_flag_rules_v2"

type readerCase struct {
	ID       string                        `json:"id"`
	Template string                        `json:"template"`
	Remove   []string                      `json:"remove"`
	Set      map[string]stdjson.RawMessage `json:"set"`
	Reader   struct {
		RequestedKey  string             `json:"requested_key"`
		Value         interface{}        `json:"value"`
		ConfigVersion *int               `json:"config_version"`
		ErrorCode     *string            `json:"error_code"`
		LegacyPayload stdjson.RawMessage `json:"legacy_payload"`
	} `json:"reader"`
}

func loadRulesV2Fixture(t *testing.T, name string, into interface{}) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(rulesV2FixtureDir, name))
	require.NoError(t, err)
	require.NoError(t, stdjson.Unmarshal(data, into))
}

// body builds the case's response: its template with members removed and set by
// JSON pointer. Set members keep their exact text, so 2.0 stays 2.0.
func (c readerCase) body(t *testing.T, templates map[string]stdjson.RawMessage) string {
	t.Helper()
	var document map[string]interface{}
	require.NoError(t, stdjson.Unmarshal(templates[c.Template], &document))
	parent := func(pointer string) (map[string]interface{}, string) {
		tokens := strings.Split(pointer, "/")[1:]
		target := document
		for _, token := range tokens[:len(tokens)-1] {
			target = target[token].(map[string]interface{})
		}
		return target, tokens[len(tokens)-1]
	}
	for _, pointer := range c.Remove {
		target, last := parent(pointer)
		delete(target, last)
	}
	for pointer, value := range c.Set {
		target, last := parent(pointer)
		target[last] = value
	}
	body, err := stdjson.Marshal(document)
	require.NoError(t, err)
	return string(body)
}

func newFlagsV4Client(t *testing.T, body string) (Client, *eventCapture) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveCaptureOK(w, r) {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(server.Close)
	client, capture, _ := newEvalClient(t, server)
	return client, capture
}

func TestRulesV2FixturesAreUnchanged(t *testing.T) {
	var source struct {
		Files map[string]struct {
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	loadRulesV2Fixture(t, "SOURCE.json", &source)
	require.NotEmpty(t, source.Files)
	for name, file := range source.Files {
		data, err := os.ReadFile(filepath.Join(rulesV2FixtureDir, name))
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		require.Equal(t, file.SHA256, hex.EncodeToString(sum[:]), name)
	}
}

func TestFlagsV4ReaderFixtures(t *testing.T) {
	var fixture struct {
		Templates map[string]stdjson.RawMessage `json:"templates"`
		Cases     []readerCase                  `json:"cases"`
	}
	loadRulesV2Fixture(t, "readers.json", &fixture)
	require.NotEmpty(t, fixture.Cases)

	for _, test := range fixture.Cases {
		t.Run(test.ID, func(t *testing.T) {
			var response FlagsResponse
			require.NoError(t, json.Unmarshal([]byte(test.body(t, fixture.Templates)), &response))
			key := test.Reader.RequestedKey
			detail, found := response.Flags[key]

			switch code := deref(test.Reader.ErrorCode); code {
			case "FLAG_NOT_FOUND":
				require.False(t, found)
			case "PARSE_ERROR", "GENERAL":
				require.Equal(t, code == "GENERAL", flagDetailFailed(detail))
				require.Equal(t, code == "PARSE_ERROR", flagDetailUnreadable(detail))
				require.False(t, detail.Enabled)
				require.Empty(t, detail.Metadata.Payload)
				require.Nil(t, detail.record.value)
			default:
				require.False(t, flagDetailFailed(detail))
				require.Equal(t, test.Reader.Value, detail.GetValue())
				require.Equal(t, deref(test.Reader.ConfigVersion), detail.record.configVersion)
				payload, err := decodePayload(detail.Metadata.Payload)
				require.NoError(t, err)
				if len(test.Reader.LegacyPayload) > 0 {
					require.JSONEq(t, string(test.Reader.LegacyPayload), payload)
				} else {
					require.Empty(t, payload)
				}
			}
		})
	}
}

func TestFlagsV4TypedValueCorpus(t *testing.T) {
	var corpus struct {
		Cases []struct {
			ID   string `json:"id"`
			Flag struct {
				Key string `json:"key"`
			} `json:"flag"`
			Expected struct {
				Status string             `json:"status"`
				Value  stdjson.RawMessage `json:"value"`
				Reason string             `json:"reason"`
			} `json:"expected"`
			Legacy struct {
				Value   interface{}        `json:"value"`
				Payload stdjson.RawMessage `json:"payload"`
			} `json:"legacy"`
		} `json:"cases"`
	}
	loadRulesV2Fixture(t, "v2_value_evaluation.json", &corpus)

	ran := 0
	for _, test := range corpus.Cases {
		if test.Expected.Status != "success" {
			continue
		}
		ran++
		t.Run(test.ID, func(t *testing.T) {
			raw := `{"key":"` + test.Flag.Key + `","value":` + string(test.Expected.Value) +
				`,"reason":{"code":"` + test.Expected.Reason + `","condition_index":null},` +
				`"metadata":{"id":401,"version":3,"config_version":2,"payload":null}}`
			detail, typed := readFlagDetail(test.Flag.Key, json.RawMessage(raw))
			require.True(t, typed)
			require.False(t, flagDetailFailed(detail))
			require.Equal(t, test.Legacy.Value, detail.GetValue())
			payload, err := decodePayload(detail.Metadata.Payload)
			require.NoError(t, err)
			if string(test.Legacy.Payload) == "null" {
				require.Empty(t, payload)
			} else {
				require.JSONEq(t, string(test.Legacy.Payload), payload)
			}
			if string(test.Expected.Value) == "null" {
				require.Nil(t, detail.record.value)
			} else {
				require.JSONEq(t, string(test.Expected.Value), string(detail.record.value))
			}
		})
	}
	require.NotZero(t, ran)
}

func TestReadFlagDetailKeepsRecordContext(t *testing.T) {
	detail, typed := readFlagDetail("garden", json.RawMessage(`{
		"key": "another-key",
		"value": "arm-value",
		"reason": {"code": "experiment_split", "condition_index": 1, "description": "Assigned variant 'test'"},
		"metadata": {"id": 12, "version": 8, "config_version": 2, "description": null, "payload": null,
			"has_experiment": true, "rule_type": "experiment", "rule_id": "rule-1", "variant_key": "test", "forced_variant": true}
	}`))

	require.True(t, typed)
	require.Equal(t, FlagDetail{
		Key:     "garden",
		Enabled: true,
		Variant: Ptr("arm-value"),
		Reason:  &FlagReason{Code: "experiment_split", Description: "Assigned variant 'test'", ConditionIndex: Ptr(1)},
		Metadata: FlagMetadata{
			ID: 12, Version: 8, Payload: json.RawMessage("null"), HasExperiment: Ptr(true),
		},
		record: &flagRecord{
			value: json.RawMessage(`"arm-value"`), configVersion: 2,
			ruleType: "experiment", ruleID: "rule-1", variantKey: "test", forcedVariant: true,
		},
	}, detail)
}

func TestReadFlagDetailIgnoresRuleContextOfOlderRecord(t *testing.T) {
	detail, typed := readFlagDetail("garden", json.RawMessage(`{
		"key": "garden", "enabled": true, "variant": "compact",
		"metadata": {"id": 1, "version": 2, "config_version": 2, "rule_type": 7, "rule_id": "rule-1", "variant_key": "arm"}
	}`))

	require.False(t, typed)
	require.False(t, flagDetailFailed(detail))
	require.Equal(t, "compact", detail.GetValue())
	require.Equal(t, &flagRecord{value: json.RawMessage(`"compact"`), configVersion: 1}, detail.record)
}

func TestUnreadableFlagRecordAffectsOnlyItsFlag(t *testing.T) {
	tests := map[string]struct{ record, field string }{
		"not an object":           {`"on"`, "record"},
		"null":                    {`null`, "record"},
		"key":                     {`{"key":1,"value":true}`, "key"},
		"array value":             {`{"value":[1]}`, "value"},
		"failed":                  {`{"value":true,"failed":"no"}`, "failed"},
		"reason":                  {`{"value":true,"reason":"matched"}`, "reason"},
		"reason.code":             {`{"value":true,"reason":{"code":1}}`, "reason.code"},
		"reason.description":      {`{"value":true,"reason":{"description":1}}`, "reason.description"},
		"reason.condition_index":  {`{"value":true,"reason":{"condition_index":1.5}}`, "reason.condition_index"},
		"metadata":                {`{"value":true,"metadata":[]}`, "metadata"},
		"metadata.id":             {`{"value":true,"metadata":{"id":"1"}}`, "metadata.id"},
		"metadata.version":        {`{"value":true,"metadata":{"version":true}}`, "metadata.version"},
		"metadata.description":    {`{"value":true,"metadata":{"description":1}}`, "metadata.description"},
		"metadata.has_experiment": {`{"value":true,"metadata":{"has_experiment":1}}`, "metadata.has_experiment"},
		"metadata.forced_variant": {`{"value":true,"metadata":{"forced_variant":"x"}}`, "metadata.forced_variant"},
		"metadata.config_version": {`{"value":true,"metadata":{"config_version":"2"}}`, "metadata.config_version"},
		"metadata.rule_type":      {`{"value":true,"metadata":{"rule_type":1}}`, "metadata.rule_type"},
		"metadata.rule_id":        {`{"value":true,"metadata":{"rule_id":1}}`, "metadata.rule_id"},
		"metadata.variant_key":    {`{"value":true,"metadata":{"variant_key":1}}`, "metadata.variant_key"},
		"metadata.experiment_id":  {`{"value":true,"metadata":{"experiment_id":"1"}}`, "metadata.experiment_id"},
		"older enabled":           {`{"enabled":"true"}`, "enabled"},
		"older variant":           {`{"enabled":true,"variant":3}`, "variant"},
		"older metadata.id":       {`{"enabled":true,"metadata":{"id":"1"}}`, "metadata.id"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var response FlagsResponse
			require.NoError(t, json.Unmarshal([]byte(`{"flags":{"broken":`+test.record+`,"sibling":{"value":"on"}}}`), &response))

			broken := response.Flags["broken"]
			require.Equal(t, FlagDetail{
				Key: "broken", record: &flagRecord{unreadableField: test.field},
			}, broken)
			require.Equal(t, "on", response.Flags["sibling"].GetValue())
		})
	}
}

// The same flags in the v=4 record and the older one.
const (
	typedFlags = `{"requestId":"r","flags":{
		"on":{"key":"on","value":true,"reason":{"code":"condition_match","condition_index":0,"description":"Matched"},"metadata":{"id":1,"version":2,"config_version":1,"payload":"{\"a\":1}","has_experiment":false}},
		"off":{"key":"off","value":false,"metadata":{"id":2,"version":1,"config_version":1,"payload":null}},
		"variant":{"key":"variant","value":"compact","metadata":{"id":3,"version":1,"config_version":1,"payload":"\"text\"","variant_key":"compact"}},
		"none":{"key":"none","value":null,"metadata":{"id":4,"version":1,"config_version":2,"payload":null}},
		"number":{"key":"number","value":12.50,"metadata":{"id":5,"version":1,"config_version":2,"payload":null}},
		"object":{"key":"object","value":{ "b": [1, 2] },"metadata":{"id":6,"version":1,"config_version":2,"payload":"\"ignored\""}},
		"failed":{"key":"failed","value":null,"failed":true,"metadata":{"id":7,"version":1,"config_version":1,"payload":null}}}}`
	olderFlags = `{"requestId":"r","flags":{
		"on":{"key":"on","enabled":true,"variant":null,"reason":{"code":"condition_match","condition_index":0,"description":"Matched"},"metadata":{"id":1,"version":2,"payload":"{\"a\":1}","has_experiment":false}},
		"off":{"key":"off","enabled":false,"variant":null,"metadata":{"id":2,"version":1,"payload":null}},
		"variant":{"key":"variant","enabled":true,"variant":"compact","metadata":{"id":3,"version":1,"payload":"\"text\""}},
		"none":{"key":"none","enabled":false,"variant":null,"metadata":{"id":4,"version":1,"payload":null}},
		"number":{"key":"number","enabled":true,"variant":null,"metadata":{"id":5,"version":1,"payload":"12.50"}},
		"object":{"key":"object","enabled":true,"variant":null,"metadata":{"id":6,"version":1,"payload":"{\"b\":[1,2]}"}},
		"failed":{"key":"failed","enabled":false,"variant":null,"failed":true,"metadata":{"id":7,"version":1,"payload":null}}}}`
)

type legacyRead struct {
	Result  *FeatureFlagResult
	Err     string
	Flag    interface{}
	Payload string
	Event   Properties
}

func readLegacyFlags(t *testing.T, body string) (map[string]legacyRead, map[string]interface{}) {
	t.Helper()
	client, capture := newFlagsV4Client(t, body)
	snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user"})
	require.NoError(t, err)

	reads := map[string]legacyRead{}
	for _, key := range []string{"on", "off", "variant", "none", "number", "object", "failed", "missing"} {
		read := legacyRead{Flag: snapshot.GetFlag(key), Payload: snapshot.GetFlagPayload(key)}
		read.Result, err = client.GetFeatureFlagResult(FeatureFlagPayload{Key: key, DistinctId: "user", SendFeatureFlagEvents: Ptr(false)})
		if err != nil {
			read.Err = err.Error()
		}
		reads[key] = read
	}
	events := flushAndWaitForEvents(t, client, capture)
	for key, read := range reads {
		event := findEvent(events, "$feature_flag_called", key)
		require.NotNil(t, event, key)
		read.Event = event.Properties
		reads[key] = read
	}
	all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user"})
	require.NoError(t, err)
	return reads, all
}

func TestFlagsV4GettersAndEventsMatchOlderResponse(t *testing.T) {
	typed, typedAll := readLegacyFlags(t, typedFlags)
	older, olderAll := readLegacyFlags(t, olderFlags)

	require.Equal(t, older, typed)
	require.Equal(t, olderAll, typedAll)
	require.Equal(t, map[string]interface{}{
		"on": true, "off": false, "variant": "compact", "none": false, "number": true, "object": true,
	}, typedAll)
	require.Equal(t, "12.50", typed["number"].Payload)
	require.Equal(t, `{"b":[1,2]}`, typed["object"].Payload)
}

func TestUnreadableFlagRecordReadsAsDisabled(t *testing.T) {
	client, capture := newFlagsV4Client(t, `{"flags":{"broken":{"value":[],"metadata":{"id":42,"version":7}},"sibling":{"value":true}}}`)

	result, err := client.GetFeatureFlagResult(FeatureFlagPayload{Key: "broken", DistinctId: "single"})
	require.NoError(t, err)
	require.False(t, result.Enabled)
	require.Nil(t, result.RawPayload)

	all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "single"})
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"broken": false, "sibling": true}, all)

	snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "snapshot"})
	require.NoError(t, err)
	require.Equal(t, false, snapshot.GetFlag("broken"))
	require.Empty(t, snapshot.GetFlagPayload("broken"))
	require.Equal(t, true, snapshot.GetFlag("sibling"))

	events := 0
	for _, event := range flushAndWaitForEvents(t, client, capture) {
		if event.Properties["$feature_flag"] != "broken" {
			continue
		}
		events++
		require.Equal(t, false, event.Properties["$feature_flag_response"])
		require.Equal(t, FeatureFlagErrorEvaluationFailed, event.Properties["$feature_flag_error"])
		require.NotContains(t, event.Properties, "$feature_flag_id")
		require.NotContains(t, event.Properties, "$feature_flag_version")
	}
	require.Equal(t, 2, events)
}

func TestUnreadableFlagRecordWithLocalEvaluation(t *testing.T) {
	client, capture, _ := newUnresolvedFlagsClient(t,
		localDefinitions(betaUIDefinition, continuityCheckoutDefinition),
		`{"flags":{"beta-ui":{"value":[]},"checkout":{"value":[]}}}`)

	result, err := client.GetFeatureFlagResult(FeatureFlagPayload{Key: "checkout", DistinctId: "user"})
	require.NoError(t, err)
	require.False(t, result.Enabled)
	require.Equal(t, FeatureFlagErrorEvaluationFailed, flagCalledError(t, client, capture, "checkout"))

	// The local value of beta-ui is kept.
	want := map[string]interface{}{"beta-ui": true, "checkout": false}
	all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user"})
	require.NoError(t, err)
	require.Equal(t, want, all)
	require.NoError(t, client.Enqueue(Capture{DistinctId: "user", Event: "enriched", SendFeatureFlags: SendFeatureFlags(true)}))
	for _, event := range flushAndWaitForEvents(t, client, capture) {
		if event.Event == "enriched" {
			require.Equal(t, true, event.Properties["$feature/beta-ui"])
			require.Equal(t, false, event.Properties["$feature/checkout"])
			return
		}
	}
	t.Fatal("the enriched event was not sent")
}

func TestUnreadableFailedFlagRecordStaysFailed(t *testing.T) {
	client, _ := newFlagsV4Client(t, `{"flags":{"failed":{"value":null,"failed":true,"metadata":{"id":"1"}}}}`)

	_, err := client.GetFeatureFlagResult(FeatureFlagPayload{Key: "failed", DistinctId: "user"})
	require.ErrorIs(t, err, ErrFlagNotFound)
	all, err := client.GetAllFlags(FeatureFlagPayloadNoKey{DistinctId: "user"})
	require.NoError(t, err)
	require.Empty(t, all)
}

func TestOlderFlagsResponseIsLoggedOncePerClient(t *testing.T) {
	tests := map[string]struct {
		body string
		logs int
	}{
		"typed records":       {typedFlags, 0},
		"older records":       {olderFlags, 1},
		"legacy maps":         {`{"featureFlags":{"on":true}}`, 1},
		"no flags":            {`{"flags":{}}`, 0},
		"no flags in the map": {`{"featureFlags":{}}`, 0},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var versions []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				versions = append(versions, r.URL.Query().Get("v"))
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			logger := &debugCountingLogger{}
			client, err := newFlagsClient("key", server.URL, http.Client{}, DefaultFeatureFlagRequestTimeout, logger, nil)
			require.NoError(t, err)
			for i := 0; i < 2; i++ {
				_, err = client.makeFlagsRequest("user", nil, nil, nil, nil, nil, false, nil)
				require.NoError(t, err)
			}
			require.Equal(t, []string{"4", "4"}, versions)
			require.Equal(t, test.logs, logger.count)
		})
	}
}

type debugCountingLogger struct {
	captureLogger
	count int
}

func (l *debugCountingLogger) Debugf(format string, _ ...interface{}) {
	if format == flagsWithoutTypedValuesMessage {
		l.count++
	}
}
