package posthog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// checkout is unresolved locally, beta-ui resolves locally to true, and
// remote-only and disabled have no local definition.
const remoteFailedRecords = `{"errorsWhileComputingFlags":true,"flags":{
	"checkout":{"key":"checkout","enabled":false,"failed":true,"reason":{"code":"dependency_error","description":"dependency_error"},"metadata":{"id":42,"version":3,"payload":"\"remote\""}},
	"remote-only":{"key":"remote-only","enabled":false,"failed":true,"metadata":{"id":43,"version":1,"payload":"\"remote\""}},
	"beta-ui":{"key":"beta-ui","enabled":false,"failed":true,"metadata":{"id":2,"version":1}},
	"disabled":{"key":"disabled","enabled":false,"metadata":{"id":7,"version":1}}}}`

func evaluateFlagsWithFailedRecords(t *testing.T) (Client, *eventCapture, *FeatureFlagEvaluations) {
	t.Helper()
	cli, capture, _ := newUnresolvedFlagsClient(t, localDefinitions(betaUIDefinition, continuityCheckoutDefinition), remoteFailedRecords)
	snapshot, err := cli.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123"})
	require.NoError(t, err)
	return cli, capture, snapshot
}

func TestEvaluateFlags_FailedRemoteRecordHasNoValue(t *testing.T) {
	t.Parallel()
	_, _, snapshot := evaluateFlagsWithFailedRecords(t)

	require.Equal(t, []string{"beta-ui", "disabled"}, snapshot.Keys())
	for _, key := range []string{"checkout", "remote-only"} {
		require.Nil(t, snapshot.GetFlag(key), key)
		require.False(t, snapshot.IsEnabled(key), key)
		require.Empty(t, snapshot.GetFlagPayload(key), key)
	}
	require.Equal(t, false, snapshot.GetFlag("disabled"))
}

func TestEvaluateFlags_FailedRemoteRecordKeepsLocalValue(t *testing.T) {
	t.Parallel()
	_, _, snapshot := evaluateFlagsWithFailedRecords(t)

	require.Equal(t, true, snapshot.GetFlag("beta-ui"))
	require.True(t, snapshot.flags["beta-ui"].LocallyEvaluated)
}

func TestEvaluateFlags_FailedRemoteRecordStaysUnresolved(t *testing.T) {
	t.Parallel()
	_, _, snapshot := evaluateFlagsWithFailedRecords(t)

	require.Equal(t, map[string]UnresolvedFlagReason{"checkout": UnresolvedFlagReasonExperienceContinuity}, snapshot.UnresolvedFlags())
}

func TestEvaluateFlags_FailedRemoteRecordReportsEvaluationFailed(t *testing.T) {
	t.Parallel()
	cli, capture, snapshot := evaluateFlagsWithFailedRecords(t)

	snapshot.GetFlag("checkout")
	snapshot.GetFlag("remote-only")
	events := flushAndWaitForEvents(t, cli, capture)

	checkout := findEvent(events, "$feature_flag_called", "checkout")
	require.NotNil(t, checkout)
	require.Nil(t, checkout.Properties["$feature_flag_response"])
	require.Nil(t, checkout.Properties["$feature/checkout"])
	require.NotContains(t, checkout.Properties, "$feature_flag_payload")
	require.EqualValues(t, 42, checkout.Properties["$feature_flag_id"])
	require.EqualValues(t, 3, checkout.Properties["$feature_flag_version"])
	require.Equal(t, "dependency_error", checkout.Properties["$feature_flag_reason"])
	require.Equal(t,
		FeatureFlagErrorErrorsWhileComputing+","+FeatureFlagErrorEvaluationFailed+","+FeatureFlagErrorLocalEvaluationInconclusive,
		checkout.Properties["$feature_flag_error"])

	remoteOnly := findEvent(events, "$feature_flag_called", "remote-only")
	require.NotNil(t, remoteOnly)
	require.Nil(t, remoteOnly.Properties["$feature_flag_response"])
	require.Equal(t,
		FeatureFlagErrorErrorsWhileComputing+","+FeatureFlagErrorEvaluationFailed,
		remoteOnly.Properties["$feature_flag_error"])
}

func TestEvaluateFlags_FailedRemoteRecordIsNotAttachedToCapture(t *testing.T) {
	t.Parallel()
	_, _, snapshot := evaluateFlagsWithFailedRecords(t)

	properties := snapshot.eventProperties()
	require.NotContains(t, properties, "$feature/checkout")
	require.NotContains(t, properties, "$feature/remote-only")
	require.Equal(t, false, properties["$feature/disabled"])
	require.Equal(t, []string{"beta-ui"}, properties["$active_feature_flags"])
}

func TestEvaluateFlags_OnlyRetainsFailedRemoteRecordDiagnostics(t *testing.T) {
	t.Parallel()
	cli, capture, snapshot := evaluateFlagsWithFailedRecords(t)
	logger := cli.(*client).Logger.(*captureLogger)

	filtered := snapshot.Only([]string{"remote-only", "disabled"})

	requireNoOnlyWarning(t, logger)
	require.Equal(t, []string{"disabled"}, filtered.Keys())
	require.Empty(t, filtered.GetFlagPayload("remote-only"))
	require.NotContains(t, filtered.eventProperties(), "$feature/remote-only")
	require.Nil(t, filtered.GetFlag("remote-only"))

	event := findEvent(flushAndWaitForEvents(t, cli, capture), "$feature_flag_called", "remote-only")
	require.NotNil(t, event)
	require.Nil(t, event.Properties["$feature_flag_response"])
	require.EqualValues(t, 43, event.Properties["$feature_flag_id"])
	require.Equal(t,
		FeatureFlagErrorErrorsWhileComputing+","+FeatureFlagErrorEvaluationFailed,
		event.Properties["$feature_flag_error"])
}

func TestEvaluateFlags_OnlyAccessedRetainsFailedRemoteRecordDiagnostics(t *testing.T) {
	t.Parallel()
	cli, _, snapshot := evaluateFlagsWithFailedRecords(t)
	logger := cli.(*client).Logger.(*captureLogger)

	snapshot.GetFlag("remote-only")
	filtered := snapshot.OnlyAccessed()

	require.Empty(t, filtered.Keys())
	require.Nil(t, filtered.GetFlag("remote-only"))
	require.NotContains(t, filtered.eventProperties(), "$feature/remote-only")
	filtered.Only([]string{"remote-only"})
	requireNoOnlyWarning(t, logger)
}

func TestEvaluateFlags_FiltersTreatUnresolvedFailedKeyAsAbsent(t *testing.T) {
	t.Parallel()
	cli, capture, snapshot := evaluateFlagsWithFailedRecords(t)
	logger := cli.(*client).Logger.(*captureLogger)

	filtered := snapshot.Only([]string{"checkout", "remote-only"})

	require.Contains(t, strings.Join(logger.snapshot(), "\n"), "will be dropped: %s|\"checkout\"")
	require.NotContains(t, filtered.failedFlags, "checkout")
	require.Contains(t, filtered.failedFlags, "remote-only")

	snapshot.GetFlag("checkout")
	require.NotContains(t, snapshot.OnlyAccessed().failedFlags, "checkout")
	require.Contains(t, snapshot.UnresolvedFlags(), "checkout")

	events := flushAndWaitForEvents(t, cli, capture)
	event := findEvent(events, "$feature_flag_called", "checkout")
	require.NotNil(t, event)
	require.Contains(t, event.Properties["$feature_flag_error"], FeatureFlagErrorLocalEvaluationInconclusive)
}

func TestEvaluateFlags_SilentReadOfFailedRemoteRecordSendsNoEvent(t *testing.T) {
	t.Parallel()
	cli, capture, snapshot := evaluateFlagsWithFailedRecords(t)

	silent := GetFlagOptions{SendFeatureFlagEvents: Ptr(false)}
	require.Nil(t, snapshot.GetFlagWithOptions("remote-only", silent))
	require.Contains(t, snapshot.OnlyAccessed().failedFlags, "remote-only")
	require.Empty(t, flagCalledEvents(t, cli, capture))

	require.Nil(t, snapshot.GetFlag("remote-only"))
	events := flagCalledEvents(t, cli, capture)
	require.Len(t, events, 1)
	require.Equal(t,
		FeatureFlagErrorErrorsWhileComputing+","+FeatureFlagErrorEvaluationFailed,
		events[0].Properties["$feature_flag_error"])
}

func TestEvaluateFlags_FailedRemoteRecordKeepsExperimentAndMinimalShape(t *testing.T) {
	t.Parallel()
	server := newMinimalEventsRemoteServer(t, `{"minimalFlagCalledEvents":true,"flags":{
		"experiment-failed":{"key":"experiment-failed","enabled":false,"failed":true,"metadata":{"id":1,"version":1,"has_experiment":true}},
		"plain-failed":{"key":"plain-failed","enabled":false,"failed":true,"metadata":{"id":2,"version":1,"has_experiment":false}}}}`)
	cli, capture, _ := newEvalClient(t, server)
	snapshot, err := cli.EvaluateFlags(EvaluateFlagsPayload{DistinctId: "user-123"})
	require.NoError(t, err)

	snapshot.GetFlag("experiment-failed")
	snapshot.GetFlag("plain-failed")
	events := flushAndWaitForEvents(t, cli, capture)

	experiment := findEvent(events, "$feature_flag_called", "experiment-failed")
	require.NotNil(t, experiment)
	require.Equal(t, true, experiment.Properties["$feature_flag_has_experiment"])
	require.Equal(t, FeatureFlagErrorEvaluationFailed, experiment.Properties["$feature_flag_error"])
	require.Contains(t, experiment.Properties, "$feature/experiment-failed")

	plain := findEvent(events, "$feature_flag_called", "plain-failed")
	require.NotNil(t, plain)
	require.Equal(t, false, plain.Properties["$feature_flag_has_experiment"])
	require.Equal(t, FeatureFlagErrorEvaluationFailed, plain.Properties["$feature_flag_error"])
	require.Nil(t, plain.Properties["$feature_flag_response"])
	require.NotContains(t, plain.Properties, "$feature/plain-failed")
}

func requireNoOnlyWarning(t *testing.T, logger *captureLogger) {
	t.Helper()
	for _, warning := range logger.snapshot() {
		require.NotContains(t, warning, "FeatureFlagEvaluations.Only()")
	}
}
