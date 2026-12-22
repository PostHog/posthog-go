package posthog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

var untypedTypeStates = []struct {
	name  string
	field string
}{
	{name: "omitted", field: ""},
	{name: "null", field: `"type": null, `},
	{name: "empty", field: `"type": "", `},
}

func untypedPlanFilter(typeField string) string {
	return `{` + typeField + `"key": "plan", "operator": "exact", "value": "pro"}`
}

func TestUntypedConditionFilterIsUnsupported(t *testing.T) {
	for _, typeState := range untypedTypeStates {
		t.Run(typeState.name, func(t *testing.T) {
			definitions := localDefinitions(
				flagDefinition("untyped", flagCondition(100, untypedPlanFilter(typeState.field))),
				flagDefinition("sibling", flagCondition(100)),
			)

			_, err := computeDefinedFlag(t, definitions, "untyped", Properties{"plan": "pro"})
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)

			// The local-only snapshot reports the flag as unresolved and leaves the sibling alone.
			client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteNoFlags)
			snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
				DistinctId:          "user-123",
				PersonProperties:    Properties{"plan": "pro"},
				OnlyEvaluateLocally: true,
			})
			require.NoError(t, err)
			require.Nil(t, snapshot.GetFlag("untyped"))
			require.Equal(t, UnresolvedFlagReasonUnsupportedDefinition, snapshot.UnresolvedFlags()["untyped"])
			require.Equal(t, true, snapshot.GetFlag("sibling"))
			require.Zero(t, remoteCalls.Load())
		})
	}
}

func TestUntypedDateFilterIsUnsupported(t *testing.T) {
	for _, typeState := range untypedTypeStates {
		t.Run(typeState.name, func(t *testing.T) {
			definitions := localDefinitions(flagDefinition("created-untyped", flagCondition(100,
				`{`+typeState.field+`"key": "created_at", "operator": "is_date_after", "value": "2025-01-01"}`)))

			_, err := computeDefinedFlag(t, definitions, "created-untyped", Properties{"created_at": "2026-06-01"})
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
		})
	}
}

func TestUntypedConditionFilterFallsBackToFlags(t *testing.T) {
	definitions := localDefinitions(flagDefinition("untyped", flagCondition(100, untypedPlanFilter(""))))
	remote := `{"flags": {"untyped": {"key": "untyped", "enabled": true, "metadata": {"id": 1, "version": 1}}}}`
	client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remote)

	got, err := client.GetFeatureFlag(FeatureFlagPayload{
		Key:              "untyped",
		DistinctId:       "user-123",
		PersonProperties: Properties{"plan": "pro"},
	})
	require.NoError(t, err)
	require.Equal(t, true, got)
	require.Equal(t, int32(1), remoteCalls.Load())
}

func TestUntypedConditionFilterDefersTheWholeFlag(t *testing.T) {
	untyped := untypedPlanFilter("")
	t.Run("another condition matches", func(t *testing.T) {
		definitions := localDefinitions(flagDefinition("untyped-or-catch-all",
			flagCondition(100, untyped),
			flagCondition(100),
		))

		_, err := computeDefinedFlag(t, definitions, "untyped-or-catch-all", Properties{"plan": "free"})
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
	})
	t.Run("a sibling filter is false", func(t *testing.T) {
		conditions := `{"properties": [
			{"key": "region", "operator": "exact", "value": "eu"},
			{"key": "plan", "type": "person", "operator": "exact", "value": "pro"}
		], "rollout_percentage": 100}`
		definitions := localDefinitions(flagDefinition("untyped-and-false", conditions))

		_, err := computeDefinedFlag(t, definitions, "untyped-and-false", Properties{"plan": "free", "region": "eu"})
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
	})
}

func TestUntypedConditionFilterDefersBeforeEarlyReturns(t *testing.T) {
	untyped := untypedPlanFilter("")
	tests := []struct {
		name       string
		definition string
		properties Properties
	}{
		{
			name: "inactive flag",
			definition: `{"key": "untyped-early", "active": false, "filters": {"groups": [` +
				flagCondition(100, untyped) + `]}}`,
			properties: Properties{"plan": "pro"},
		},
		{
			name: "feature enrollment",
			definition: `{"key": "untyped-early", "active": true, "filters": {"feature_enrollment": true, "groups": [` +
				flagCondition(100, untyped) + `]}}`,
			properties: Properties{"$feature_enrollment/untyped-early": true},
		},
		{
			name: "holdout",
			definition: `{"key": "untyped-early", "active": true, "filters": {
				"holdout": {"id": 727, "exclusion_percentage": 100},
				"groups": [` + flagCondition(100, untyped) + `]}}`,
			properties: Properties{"plan": "pro"},
		},
		{
			name: "group flag without a group key",
			definition: `{"key": "untyped-early", "active": true, "filters": {"aggregation_group_type_index": 0, "groups": [` +
				flagCondition(100, untyped) + `]}}`,
			properties: Properties{"plan": "pro"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := computeDefinedFlag(t, localDefinitions(tt.definition), "untyped-early", tt.properties)
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
		})
	}
}

func TestUntypedConditionFilterMakesDefinitionUnsupported(t *testing.T) {
	for _, active := range []bool{true, false} {
		name := "inactive"
		if active {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			activeField := "false"
			if active {
				activeField = "true"
			}
			definitions := localDefinitions(
				`{"key": "untyped", "active": `+activeField+`, "filters": {"groups": [`+
					flagCondition(100, untypedPlanFilter(""))+`]}}`,
				flagDefinition("sibling", flagCondition(100)),
			)
			poller := newDefinitionsPoller(t, definitions)
			state := poller.state.Load()
			require.Equal(t, UnresolvedFlagReasonUnsupportedDefinition,
				definitionUnresolvedReason(state.flagsByKey["untyped"], state, state.cohorts, false))
			require.Equal(t, UnresolvedFlagReason(""),
				definitionUnresolvedReason(state.flagsByKey["sibling"], state, state.cohorts, false))
		})
	}
}

func TestUntypedConditionFilterInGroupFlagIsUnsupported(t *testing.T) {
	for _, typeState := range untypedTypeStates {
		t.Run(typeState.name, func(t *testing.T) {
			orgFlag := orgFlagDefinition("org-untyped", flagCondition(100, untypedPlanFilter(typeState.field)))

			_, err := computeKnownAbsentFlag(t, knownAbsentDefinitions(orgFlag), "org-untyped",
				Groups{"organization": "acme"}, Properties{"plan": "free"}, map[string]Properties{"organization": {"plan": "pro"}}, nil)

			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
		})
	}
}

func TestUntypedDependencyIsUnresolved(t *testing.T) {
	for _, dependencyActive := range []bool{true, false} {
		for _, expected := range []bool{true, false} {
			name := "inactive"
			if dependencyActive {
				name = "active"
			}
			t.Run(name+"/expects-"+boolName(expected), func(t *testing.T) {
				activeField := "false"
				if dependencyActive {
					activeField = "true"
				}
				dependency := `{"key": "untyped", "active": ` + activeField + `, "filters": {"groups": [` +
					flagCondition(100, untypedPlanFilter("")) + `]}}`
				definitions := localDefinitions(
					dependency,
					flagDefinition("dependent", flagCondition(100, flagDependencyFilter("untyped", expected, "untyped"))),
					flagDefinition("sibling", flagCondition(100)),
				)

				_, err := computeDefinedFlag(t, definitions, "dependent", Properties{"plan": "pro"})
				requireUnresolvedReason(t, err, UnresolvedFlagReasonUnresolvedDependency)

				client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteNoFlags)
				snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
					DistinctId:          "user-123",
					PersonProperties:    Properties{"plan": "pro"},
					OnlyEvaluateLocally: true,
				})
				require.NoError(t, err)
				require.Nil(t, snapshot.GetFlag("dependent"))
				require.Equal(t, UnresolvedFlagReasonUnresolvedDependency, snapshot.UnresolvedFlags()["dependent"])
				require.Equal(t, UnresolvedFlagReasonUnsupportedDefinition, snapshot.UnresolvedFlags()["untyped"])
				require.Equal(t, true, snapshot.GetFlag("sibling"))
				require.Zero(t, remoteCalls.Load())
			})
		}
	}
}

func boolName(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func TestUntypedDependencyBeforeMissingGroupShortcut(t *testing.T) {
	orgTarget := `{"key": "org-target", "active": true, "filters": {"aggregation_group_type_index": 0, "groups": [` +
		flagCondition(100) + `]}}`
	definitions := localDefinitions(
		orgTarget,
		flagDefinition("untyped", flagCondition(100, untypedPlanFilter(""))),
		flagDefinition("dependent", flagCondition(100, flagDependencyFilter("org-target", false, "untyped", "org-target"))),
	)

	_, err := computeDefinedFlag(t, definitions, "dependent", Properties{"plan": "pro"})
	requireUnresolvedReason(t, err, UnresolvedFlagReasonUnresolvedDependency)
}

func TestUntypedConditionFilterWarnsFromDefinition(t *testing.T) {
	definitions := localDefinitions(
		`{"key": "untyped", "active": false, "filters": {"groups": [`+
			flagCondition(100, untypedPlanFilter(""))+`]}}`,
		flagDefinition("sibling", flagCondition(100)),
	)
	server, _ := definitionsSequenceServer(t, definitions)
	logger := &captureLogger{}
	poller := newTestPoller(t, server.URL)
	poller.Logger = logger

	poller.fetchNewFeatureFlags()

	warnings := logger.snapshot()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], `"untyped"`)
	require.Contains(t, warnings[0], string(UnresolvedFlagReasonUnsupportedDefinition))
	require.NotContains(t, warnings[0], `"sibling"`)
}

func TestUntypedCohortLeafIsUnsupported(t *testing.T) {
	for _, typeState := range untypedTypeStates {
		t.Run(typeState.name, func(t *testing.T) {
			cohorts := `{"7": {"type": "AND", "values": [` + untypedPlanFilter(typeState.field) + `]}}`
			definitions := localDefinitionsWithCohorts(cohorts,
				flagDefinition("cohort-untyped", flagCondition(100, `{"key": "id", "type": "cohort", "value": 7}`)),
			)

			_, err := computeDefinedFlag(t, definitions, "cohort-untyped", Properties{"plan": "pro"})
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
		})
	}
}

func TestUntypedCohortLeafKeepsPerLeafComposition(t *testing.T) {
	cohorts := `{"7": {"type": "OR", "values": [` + untypedPlanFilter("") + `, ` + planFilter + `]}}`
	definitions := localDefinitionsWithCohorts(cohorts,
		flagDefinition("cohort-untyped", flagCondition(100, `{"key": "id", "type": "cohort", "value": 7}`)),
	)

	// Another leaf can decide an OR cohort even when the untyped leaf is inconclusive.
	got, err := computeDefinedFlag(t, definitions, "cohort-untyped", Properties{"plan": "paid"})
	require.NoError(t, err)
	require.Equal(t, true, got)

	// Without another deciding leaf, the cohort stays inconclusive.
	_, err = computeDefinedFlag(t, definitions, "cohort-untyped", Properties{"plan": "free"})
	requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
}

func TestUntypedCohortLeafIsNotInverted(t *testing.T) {
	for name, definitions := range map[string]string{
		"negated leaf": localDefinitionsWithCohorts(
			`{"7": {"type": "AND", "values": [`+`{"type": "", "key": "plan", "operator": "exact", "value": "pro", "negation": true}`+`]}}`,
			flagDefinition("cohort-untyped", flagCondition(100, `{"key": "id", "type": "cohort", "value": 7}`)),
		),
		"not_in cohort": localDefinitionsWithCohorts(
			`{"7": {"type": "AND", "values": [`+untypedPlanFilter("")+`]}}`,
			flagDefinition("cohort-untyped", flagCondition(100, `{"key": "id", "type": "cohort", "operator": "not_in", "value": 7}`)),
		),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := computeDefinedFlag(t, definitions, "cohort-untyped", Properties{"plan": "pro"})
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
		})
	}
}

func TestUntypedDependencyDoesNotOverrideInactiveOrContinuity(t *testing.T) {
	untyped := flagDefinition("untyped", flagCondition(100, untypedPlanFilter("")))
	inactiveDependent := `{"key": "dependent", "active": false, "filters": {"groups": [` +
		flagCondition(100, flagDependencyFilter("untyped", false, "untyped")) + `]}}`
	t.Run("inactive dependent resolves false", func(t *testing.T) {
		definitions := localDefinitions(untyped, inactiveDependent)

		got, err := computeDefinedFlag(t, definitions, "dependent", Properties{"plan": "pro"})
		require.NoError(t, err)
		require.Equal(t, false, got)

		client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteNoFlags)
		snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
			DistinctId:          "user-123",
			PersonProperties:    Properties{"plan": "pro"},
			OnlyEvaluateLocally: true,
		})
		require.NoError(t, err)
		require.Equal(t, false, snapshot.GetFlag("dependent"))
		require.NotContains(t, snapshot.UnresolvedFlags(), "dependent")
		require.Zero(t, remoteCalls.Load())
	})
	t.Run("experience continuity takes precedence", func(t *testing.T) {
		continuityDependent := `{"key": "dependent", "active": true, "ensure_experience_continuity": true, "filters": {"groups": [` +
			flagCondition(100, flagDependencyFilter("untyped", false, "untyped")) + `]}}`

		_, err := computeDefinedFlag(t, localDefinitions(untyped, continuityDependent), "dependent", Properties{"plan": "pro"})
		requireUnresolvedReason(t, err, UnresolvedFlagReasonExperienceContinuity)
	})
	t.Run("inactive dependent does not fall back remotely", func(t *testing.T) {
		client, _, remoteCalls := newUnresolvedFlagsClient(t, localDefinitions(untyped, inactiveDependent), remoteNoFlags)

		got, err := client.GetFeatureFlag(FeatureFlagPayload{
			Key:              "dependent",
			DistinctId:       "user-123",
			PersonProperties: Properties{"plan": "pro"},
		})
		require.NoError(t, err)
		require.Equal(t, false, got)
		require.Zero(t, remoteCalls.Load())
	})
	t.Run("active outer through inactive middle stays unresolved", func(t *testing.T) {
		inactiveMiddle := `{"key": "middle", "active": false, "filters": {"groups": [` +
			flagCondition(100, flagDependencyFilter("untyped", false, "untyped")) + `]}}`
		activeOuter := flagDefinition("outer", flagCondition(100, flagDependencyFilter("middle", false, "middle")))
		definitions := localDefinitions(untyped, inactiveMiddle, activeOuter)

		got, err := computeDefinedFlag(t, definitions, "middle", Properties{"plan": "pro"})
		require.NoError(t, err)
		require.Equal(t, false, got)

		_, err = computeDefinedFlag(t, definitions, "outer", Properties{"plan": "pro"})
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnresolvedDependency)
	})
}

func TestUntypedDependencyLookupUsesLastDefinitionForKey(t *testing.T) {
	untyped := flagDefinition("untyped", flagCondition(100, untypedPlanFilter("")))
	first := flagDefinition("dup", flagCondition(100, flagDependencyFilter("untyped", false, "untyped")))
	second := flagDefinition("dup", flagCondition(100))
	definitions := localDefinitions(untyped, first, second)

	got, err := computeDefinedFlag(t, definitions, "dup", Properties{"plan": "pro"})
	require.NoError(t, err)
	require.Equal(t, true, got)
}

func TestUntypedDependencyPreservesUnsupportedDefinitionPrecedence(t *testing.T) {
	untyped := flagDefinition("untyped", flagCondition(100, untypedPlanFilter("")))
	dependent := flagDefinition("dependent",
		flagCondition(100, flagDependencyFilter("untyped", false, "untyped")),
		flagCondition(100, staticCohortFilter),
	)
	definitions := localDefinitions(untyped, dependent)

	_, err := computeDefinedFlag(t, definitions, "dependent", Properties{"plan": "pro"})
	requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
}

func TestUntypedDependencyDefersWholeFlag(t *testing.T) {
	untyped := flagDefinition("untyped", flagCondition(100, untypedPlanFilter("")))
	t.Run("later condition matches", func(t *testing.T) {
		definitions := localDefinitions(
			untyped,
			flagDefinition("dependent",
				flagCondition(100, planIsProFilter),
				flagCondition(100, flagDependencyFilter("untyped", false, "untyped")),
				flagCondition(100),
			),
			flagDefinition("sibling", flagCondition(100)),
		)

		_, err := computeDefinedFlag(t, definitions, "dependent", Properties{"plan": "free"})
		requireUnresolvedReason(t, err, UnresolvedFlagReasonUnresolvedDependency)

		client, _, remoteCalls := newUnresolvedFlagsClient(t, definitions, remoteNoFlags)
		snapshot, err := client.EvaluateFlags(EvaluateFlagsPayload{
			DistinctId:          "user-123",
			PersonProperties:    Properties{"plan": "free"},
			OnlyEvaluateLocally: true,
		})
		require.NoError(t, err)
		require.Nil(t, snapshot.GetFlag("dependent"))
		require.Equal(t, UnresolvedFlagReasonUnresolvedDependency, snapshot.UnresolvedFlags()["dependent"])
		require.Equal(t, UnresolvedFlagReasonUnsupportedDefinition, snapshot.UnresolvedFlags()["untyped"])
		require.Equal(t, true, snapshot.GetFlag("sibling"))
		require.Zero(t, remoteCalls.Load())
	})
	t.Run("nested dependents", func(t *testing.T) {
		definitions := localDefinitions(
			untyped,
			flagDefinition("middle",
				flagCondition(100, flagDependencyFilter("untyped", false, "untyped")),
				flagCondition(100),
			),
			flagDefinition("outer",
				flagCondition(100, flagDependencyFilter("middle", false, "middle")),
				flagCondition(100),
			),
		)

		for _, key := range []string{"middle", "outer"} {
			_, err := computeDefinedFlag(t, definitions, key, Properties{"plan": "pro"})
			requireUnresolvedReason(t, err, UnresolvedFlagReasonUnresolvedDependency)
		}
	})
}
