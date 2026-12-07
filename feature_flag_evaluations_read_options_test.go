package posthog

import "testing"

func readOptionsSnapshot(t *testing.T) (Client, *eventCapture, *FeatureFlagEvaluations) {
	t.Helper()
	fs := newFlagsServer(t, "test-flags-v4.json")
	client, capture, _ := newEvalClient(t, fs.server)
	snap, err := client.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-1"})
	if err != nil {
		t.Fatalf("EvaluateFlags error: %v", err)
	}
	return client, capture, snap
}

func flagCalledEvents(t *testing.T, client Client, capture *eventCapture) []CaptureInApi {
	t.Helper()
	flushEvaluationEvents(t, client)
	capture.mu.Lock()
	defer capture.mu.Unlock()
	var events []CaptureInApi
	for _, ev := range capture.events {
		if ev.Event == "$feature_flag_called" {
			events = append(events, ev)
		}
	}
	return events
}

func TestSnapshotReadOptions_SilentReadSendsNoEvent(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	if !snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)}) {
		t.Error("expected enabled-flag to be enabled")
	}
	if got := snap.GetFlag("multi-variate-flag"); got != "hello" {
		t.Errorf("expected variant 'hello', got %v", got)
	}

	events := flagCalledEvents(t, client, capture)
	if len(events) != 1 || events[0].Properties["$feature_flag"] != "multi-variate-flag" {
		t.Fatalf("expected one $feature_flag_called for multi-variate-flag only, got %+v", events)
	}
}

func TestSnapshotReadOptions_SilentGetFlagSendsNoEvent(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	silent := GetFlagOptions{SendFeatureFlagEvents: Ptr(false)}
	if got := snap.GetFlagWithOptions("multi-variate-flag", silent); got != "hello" {
		t.Errorf("expected variant 'hello', got %v", got)
	}
	if got := snap.GetFlagWithOptions("disabled-flag", silent); got != false {
		t.Errorf("expected false for disabled-flag, got %v", got)
	}

	if events := flagCalledEvents(t, client, capture); len(events) != 0 {
		t.Fatalf("expected no $feature_flag_called, got %+v", events)
	}
}

func TestSnapshotReadOptions_SilentReadLeavesSnapshotDedupeUntouched(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)})
	snap.GetFlag("enabled-flag")
	snap.IsEnabled("enabled-flag")

	events := flagCalledEvents(t, client, capture)
	if len(events) != 1 || events[0].Properties["$feature_flag_response"] != true {
		t.Fatalf("expected exactly one $feature_flag_called with response true, got %+v", events)
	}
}

func TestSnapshotReadOptions_SilentReadLeavesSingleFlagGetterExposureIntact(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)})
	if _, err := client.GetFeatureFlag(FeatureFlagPayload{Key: "enabled-flag", DistinctId: "user-1"}); err != nil {
		t.Fatalf("GetFeatureFlag error: %v", err)
	}

	if events := flagCalledEvents(t, client, capture); len(events) != 1 {
		t.Fatalf("expected exactly one $feature_flag_called from the single-flag getter, got %+v", events)
	}
}

func TestSnapshotReadOptions_SilentReadsCountForOnlyAccessed(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)})
	snap.GetFlagWithOptions("disabled-flag", GetFlagOptions{SendFeatureFlagEvents: Ptr(false)})

	keys := snap.OnlyAccessed().Keys()
	if len(keys) != 2 || keys[0] != "disabled-flag" || keys[1] != "enabled-flag" {
		t.Errorf("expected OnlyAccessed to hold disabled-flag and enabled-flag, got %v", keys)
	}
	if events := flagCalledEvents(t, client, capture); len(events) != 0 {
		t.Fatalf("expected no $feature_flag_called, got %+v", events)
	}
}

func TestSnapshotReadOptions_SilentMissingKeyReportsNoMissingFlag(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	if snap.IsEnabledWithOptions("missing", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)}) {
		t.Error("expected a missing flag to be disabled")
	}
	if got := snap.GetFlagWithOptions("missing", GetFlagOptions{SendFeatureFlagEvents: Ptr(false)}); got != nil {
		t.Errorf("expected nil for a missing flag, got %v", got)
	}

	if events := flagCalledEvents(t, client, capture); len(events) != 0 {
		t.Fatalf("expected no $feature_flag_called, got %+v", events)
	}
}

func TestSnapshotReadOptions_UnsetAndTrueSendEvents(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{})
	snap.GetFlagWithOptions("multi-variate-flag", GetFlagOptions{SendFeatureFlagEvents: Ptr(true)})

	events := flagCalledEvents(t, client, capture)
	if countFlagCalledEvents(events, "enabled-flag") != 1 || countFlagCalledEvents(events, "multi-variate-flag") != 1 || len(events) != 2 {
		t.Fatalf("expected one $feature_flag_called per read, got %+v", events)
	}
}

func TestSnapshotReadOptions_NilSnapshot(t *testing.T) {
	t.Parallel()
	var snap *FeatureFlagEvaluations

	if snap.IsEnabledWithOptions("any", IsEnabledOptions{}) {
		t.Error("expected a nil snapshot to report a disabled flag")
	}
	if got := snap.GetFlagWithOptions("any", GetFlagOptions{}); got != nil {
		t.Errorf("expected a nil snapshot to return nil, got %v", got)
	}
}

func TestSnapshotReadOptions_FilteredSnapshotInheritsReportedKeysOnly(t *testing.T) {
	t.Parallel()
	hostCalls := map[string]int{}
	flag := func(key string) evaluatedFlagRecord { return evaluatedFlagRecord{Key: key, Enabled: true} }
	parent := &FeatureFlagEvaluations{
		host: featureFlagEvaluationsHost{
			captureFlagCalledIfNeeded: func(_, key string, _ interface{}, _ *string, _ Properties, _ Groups, _ bool) {
				hostCalls[key]++
			},
		},
		distinctId: "user-1",
		flags: map[string]evaluatedFlagRecord{
			"sent":       flag("sent"),
			"silent":     flag("silent"),
			"child-only": flag("child-only"),
		},
	}

	parent.IsEnabled("sent")
	parent.IsEnabledWithOptions("silent", IsEnabledOptions{SendFeatureFlagEvents: Ptr(false)})

	child := parent.OnlyAccessed()
	child.IsEnabled("sent")
	child.IsEnabled("silent")
	if hostCalls["sent"] != 1 {
		t.Errorf("expected the child to skip a key the parent already reported, got %d host calls", hostCalls["sent"])
	}
	if hostCalls["silent"] != 1 {
		t.Errorf("expected the child to report a key the parent read silently, got %d host calls", hostCalls["silent"])
	}

	parent.Only([]string{"child-only"}).IsEnabled("child-only")
	parent.IsEnabled("child-only")
	parent.IsEnabled("silent")
	if hostCalls["child-only"] != 2 || hostCalls["silent"] != 2 {
		t.Errorf("expected child reads to leave the parent's reported keys untouched, got %v", hostCalls)
	}
}

func TestSnapshotReadOptions_MissingKeyResolvesToDefaultValue(t *testing.T) {
	t.Parallel()
	_, _, snap := readOptionsSnapshot(t)

	for _, defaultValue := range []bool{false, true} {
		options := IsEnabledOptions{SendFeatureFlagEvents: Ptr(false), DefaultValue: Ptr(defaultValue)}
		if got := snap.IsEnabledWithOptions("missing", options); got != defaultValue {
			t.Errorf("expected a missing flag to resolve to the %v default, got %v", defaultValue, got)
		}
	}
}

func TestSnapshotReadOptions_FlagValueWinsOverDefaultValue(t *testing.T) {
	t.Parallel()
	_, _, snap := readOptionsSnapshot(t)

	silent := func(defaultValue bool) IsEnabledOptions {
		return IsEnabledOptions{SendFeatureFlagEvents: Ptr(false), DefaultValue: Ptr(defaultValue)}
	}
	if snap.IsEnabledWithOptions("disabled-flag", silent(true)) {
		t.Error("expected a flag that evaluates to false to win over a true default")
	}
	if !snap.IsEnabledWithOptions("multi-variate-flag", silent(false)) {
		t.Error("expected a variant flag to win over a false default")
	}
	if !snap.IsEnabledWithOptions("enabled-flag", silent(false)) {
		t.Error("expected an enabled flag to win over a false default")
	}
}

func TestSnapshotReadOptions_FailedFlagResolvesToDefaultValue(t *testing.T) {
	t.Parallel()
	_, _, snap := evaluateFlagsWithFailedRecords(t)

	options := IsEnabledOptions{SendFeatureFlagEvents: Ptr(false), DefaultValue: Ptr(true)}
	if !snap.IsEnabledWithOptions("remote-only", options) {
		t.Error("expected a flag the server could not evaluate to resolve to the default")
	}
	if snap.IsEnabledWithOptions("disabled", options) {
		t.Error("expected an evaluated false flag to win over a true default")
	}
}

func TestSnapshotReadOptions_NilSnapshotResolvesToDefaultValue(t *testing.T) {
	t.Parallel()
	var snap *FeatureFlagEvaluations

	if !snap.IsEnabledWithOptions("any", IsEnabledOptions{DefaultValue: Ptr(true)}) {
		t.Error("expected a nil snapshot to resolve to the caller default")
	}
	if snap.IsEnabledWithOptions("any", IsEnabledOptions{DefaultValue: Ptr(false)}) {
		t.Error("expected a nil snapshot to resolve to the caller default")
	}
}

func TestSnapshotReadOptions_DefaultValueLeavesTrackingUnchanged(t *testing.T) {
	t.Parallel()
	client, capture, snap := readOptionsSnapshot(t)

	if !snap.IsEnabledWithOptions("enabled-flag", IsEnabledOptions{DefaultValue: Ptr(false)}) {
		t.Error("expected enabled-flag to be enabled")
	}
	snap.IsEnabledWithOptions("disabled-flag", IsEnabledOptions{
		SendFeatureFlagEvents: Ptr(false),
		DefaultValue:          Ptr(true),
	})

	events := flagCalledEvents(t, client, capture)
	if countFlagCalledEvents(events, "enabled-flag") != 1 || len(events) != 1 {
		t.Fatalf("expected a default-valued read to track exactly as it does without one, got %+v", events)
	}
}
