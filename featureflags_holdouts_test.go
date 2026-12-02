package posthog

import (
	"math"
	"testing"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

func floatPtr(v float64) *float64 { return &v }

func stringPtr(v string) *string { return &v }

// holdoutFlag builds an active multivariate flag whose only release condition
// matches everyone and forces the "control" variant, so any result other than
// "control" or false comes from the holdout.
func holdoutFlag(holdout *Holdout) FeatureFlag {
	return FeatureFlag{
		Key:    "checkout",
		Active: true,
		Filters: Filter{
			Groups: []FeatureFlagCondition{{
				RolloutPercentage: floatPtr(100),
				Variant:           stringPtr("control"),
			}},
			Multivariate: &Variants{Variants: []FlagVariant{
				{Key: "control", RolloutPercentage: floatPtr(50)},
				{Key: "test", RolloutPercentage: floatPtr(50)},
			}},
			Holdout: holdout,
		},
	}
}

func evaluateLocally(t *testing.T, poller *FeatureFlagsPoller, flag FeatureFlag, distinctId string) interface{} {
	t.Helper()
	value, err := poller.computeFlagLocally(flag, distinctId, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	return value
}

func TestHoldoutHashMatchesServer(t *testing.T) {
	// The server hashes `holdout-<value>`; the dot-separated flag hash selects a
	// different population, so these vectors pin the separator.
	for _, tt := range []struct {
		bucketingValue string
		want           float64
	}{
		{"user-1", 0.17805599206573022},
		{"user-5", 0.6563813925994418},
	} {
		t.Run(tt.bucketingValue, func(t *testing.T) {
			got := holdoutHash(tt.bucketingValue)
			if math.Abs(got-tt.want) > 0.000000001 {
				t.Fatalf("holdoutHash(%q) = %.17f, want %.17f", tt.bucketingValue, got, tt.want)
			}
		})
	}
}

func TestHoldoutWinsOverTargetingAndVariantOverride(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(100)})
	// Release conditions that would otherwise exclude the user entirely.
	flag.Filters.Groups = []FeatureFlagCondition{{
		Properties: []FlagProperty{
			{Key: "region", Operator: "exact", Value: "USA", Type: "person"},
		},
		RolloutPercentage: floatPtr(0),
		Variant:           stringPtr("test"),
	}}

	require.Equal(t, "holdout-727", evaluateLocally(t, poller, flag, "user-1"))
}

func TestHoldoutDoesNotEnableInactiveFlag(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(100)})
	flag.Active = false

	require.Equal(t, false, evaluateLocally(t, poller, flag, "user-1"))
}

func TestNoHoldoutPreservesOrdinaryAssignment(t *testing.T) {
	poller := &FeatureFlagsPoller{}

	require.Equal(t, "control", evaluateLocally(t, poller, holdoutFlag(nil), "user-1"))
}

func TestIncompleteHoldoutPreservesOrdinaryAssignment(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	for name, holdout := range map[string]*Holdout{
		"missing id":                   {ExclusionPercentage: floatPtr(100)},
		"missing exclusion percentage": {ID: float64(727)},
		"both missing":                 {},
		"unusable id":                  {ID: []interface{}{727}, ExclusionPercentage: floatPtr(100)},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, "control", evaluateLocally(t, poller, holdoutFlag(holdout), "user-1"))
		})
	}
}

func TestHoldoutPartialMembershipMatchesServer(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(20)})

	require.Equal(t, "holdout-727", evaluateLocally(t, poller, flag, "user-1"))
	require.Equal(t, "control", evaluateLocally(t, poller, flag, "user-5"))
}

func TestHoldoutPercentageBoundariesAreInclusiveAndClamped(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	// holdoutHash("user-1") is 0.17805599206573022.
	for _, tt := range []struct {
		percentage float64
		want       interface{}
	}{
		{17.805599206573023, "holdout-727"},
		{17.8, "control"},
		{0, "control"},
		{-10, "control"},
		{100, "holdout-727"},
		{150, "holdout-727"},
	} {
		flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(tt.percentage)})
		require.Equal(t, tt.want, evaluateLocally(t, poller, flag, "user-1"), "percentage %v", tt.percentage)
	}
}

func TestHoldoutUsesFlagLevelGroupIdentity(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	groupTypeIndex := uint8(0)
	flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(20)})
	flag.Filters.AggregationGroupTypeIndex = &groupTypeIndex

	state := &flagsState{
		flagsByKey: map[string]FeatureFlag{flag.Key: flag},
		groups:     map[string]string{"0": "organization"},
	}

	// The group key is held out even though the distinct id is not.
	value, err := poller.computeFlagLocally(
		flag, "user-5", nil, Groups{"organization": "user-1"}, nil, nil, nil, state,
	)
	require.NoError(t, err)
	require.Equal(t, "holdout-727", value)
}

func TestHoldoutUsesDeviceIdentityForDeviceBucketedFlags(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	flag := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(20)})
	flag.BucketingIdentifier = stringPtr(bucketingIdentifierDevice)

	// The device id is held out even though the distinct id is not.
	value, err := poller.computeFlagLocally(flag, "user-5", stringPtr("user-1"), nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "holdout-727", value)
}

func deviceBucketedHoldoutFlag(holdout *Holdout) FeatureFlag {
	flag := holdoutFlag(holdout)
	flag.BucketingIdentifier = stringPtr(bucketingIdentifierDevice)
	return flag
}

func TestHoldoutMissingDeviceIsInconclusive(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	flag := deviceBucketedHoldoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(20)})
	flag.Filters.Groups[0].Properties = []FlagProperty{{
		Key: "region", Type: "person", Operator: "exact", Value: "USA",
	}}

	// "user-1" is held out by its distinct id; that must not substitute for a missing device id.
	for name, deviceId := range map[string]*string{"nil": nil, "empty": stringPtr("")} {
		t.Run(name, func(t *testing.T) {
			value, err := poller.computeFlagLocally(flag, "user-1", deviceId, nil, nil, nil, nil)
			var inconclusive *InconclusiveMatchError
			require.ErrorAs(t, err, &inconclusive)
			require.Nil(t, value)
		})
	}
}

func TestHoldoutMissingDeviceStillEvaluatesWhenNoIdentityNeeded(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	for name, tc := range map[string]struct {
		holdout *Holdout
		want    interface{}
	}{
		"full holdout holds everyone out without hashing": {&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(100)}, "holdout-727"},
		"incomplete holdout is skipped":                   {&Holdout{ID: float64(727)}, "control"},
		"no holdout keeps ordinary distinct id fallback":  {nil, "control"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, evaluateLocally(t, poller, deviceBucketedHoldoutFlag(tc.holdout), "user-1"))
		})
	}

	t.Run("group bucketing ignores the device id", func(t *testing.T) {
		groupTypeIndex := uint8(0)
		flag := deviceBucketedHoldoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(20)})
		flag.Filters.AggregationGroupTypeIndex = &groupTypeIndex
		state := &flagsState{
			flagsByKey: map[string]FeatureFlag{flag.Key: flag},
			groups:     map[string]string{"0": "organization"},
		}
		value, err := poller.computeFlagLocally(
			flag, "user-5", nil, Groups{"organization": "user-1"}, nil, nil, nil, state,
		)
		require.NoError(t, err)
		require.Equal(t, "holdout-727", value)
	})
}

func TestHoldoutValueIsVisibleToDependentFlags(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	checkout := holdoutFlag(&Holdout{ID: float64(727), ExclusionPercentage: floatPtr(100)})
	dependent := FeatureFlag{
		Key:    "checkout-banner",
		Active: true,
		Filters: Filter{
			Groups: []FeatureFlagCondition{{
				Properties: []FlagProperty{{
					Key:             "checkout",
					Operator:        "flag_evaluates_to",
					Value:           "holdout-727",
					Type:            "flag",
					DependencyChain: []string{"checkout"},
				}},
				RolloutPercentage: floatPtr(100),
			}},
		},
	}

	state := &flagsState{
		flagsByKey: map[string]FeatureFlag{"checkout": checkout, "checkout-banner": dependent},
		groups:     map[string]string{},
	}

	checkoutValue, err := poller.computeFlagLocally(checkout, "user-1", nil, nil, nil, nil, nil, state)
	require.NoError(t, err)
	require.Equal(t, "holdout-727", checkoutValue)

	dependentValue, err := poller.computeFlagLocally(dependent, "user-1", nil, nil, nil, nil, nil, state)
	require.NoError(t, err)
	require.Equal(t, true, dependentValue)
}

func TestHoldoutSurvivesDefinitionDecoding(t *testing.T) {
	var flag FeatureFlag
	require.NoError(t, json.Unmarshal([]byte(`{
		"key": "checkout",
		"active": true,
		"filters": {"holdout": {"id": 727, "exclusion_percentage": 12.5}}
	}`), &flag))

	require.NotNil(t, flag.Filters.Holdout)
	require.Equal(t, float64(727), flag.Filters.Holdout.ID)
	require.Equal(t, 12.5, *flag.Filters.Holdout.ExclusionPercentage)

	// A refreshed definition that omits the holdout drops it rather than
	// retaining the previous one.
	var refreshed FeatureFlag
	require.NoError(t, json.Unmarshal([]byte(`{
		"key": "checkout",
		"active": true,
		"filters": {}
	}`), &refreshed))
	require.Nil(t, refreshed.Filters.Holdout)
}

func TestHoldoutIDRendering(t *testing.T) {
	for name, id := range map[string]interface{}{
		"number": float64(727),
		"string": "727",
	} {
		t.Run(name, func(t *testing.T) {
			flag := holdoutFlag(&Holdout{ID: id, ExclusionPercentage: floatPtr(100)})
			variant, held, err := getHoldoutVariant(flag, "user-1", nil)
			require.NoError(t, err)
			require.True(t, held)
			require.Equal(t, "holdout-727", variant)
		})
	}
}

func TestDeviceBucketedConditionWithoutDeviceID(t *testing.T) {
	poller := &FeatureFlagsPoller{}
	deviceFlag := func(condition FeatureFlagCondition, multivariate *Variants) FeatureFlag {
		return FeatureFlag{
			Key:                 "device-flag",
			Active:              true,
			BucketingIdentifier: stringPtr(bucketingIdentifierDevice),
			Filters:             Filter{Groups: []FeatureFlagCondition{condition}, Multivariate: multivariate},
		}
	}
	splitVariants := &Variants{Variants: []FlagVariant{
		{Key: "control", RolloutPercentage: floatPtr(50)},
		{Key: "test", RolloutPercentage: floatPtr(50)},
	}}

	for name, flag := range map[string]FeatureFlag{
		"partial rollout":     deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(50)}, nil),
		"multivariate split":  deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100)}, splitVariants),
		"single variant":      deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100)}, &Variants{Variants: []FlagVariant{{Key: "control", RolloutPercentage: floatPtr(60)}}}),
		"invalid variant pin": deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100), Variant: stringPtr("missing")}, splitVariants),
	} {
		// "user-1" hashes inside the 50% rollout and "user-2" outside it, so bucketing
		// on the distinct id would give a definitive true or false.
		for _, distinctId := range []string{"user-1", "user-2"} {
			for deviceName, deviceId := range map[string]*string{"nil": nil, "empty": stringPtr("")} {
				t.Run(name+"/"+distinctId+"/"+deviceName, func(t *testing.T) {
					value, err := poller.computeFlagLocally(flag, distinctId, deviceId, nil, nil, nil, nil)
					var inconclusive *InconclusiveMatchError
					require.ErrorAs(t, err, &inconclusive)
					require.Equal(t, UnresolvedFlagReasonMissingContext, inconclusive.Reason)
					require.Equal(t, false, value)
				})
			}
		}
	}

	for name, tc := range map[string]struct {
		flag FeatureFlag
		want interface{}
	}{
		"full rollout":        {deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100)}, nil), true},
		"no rollout":          {deviceFlag(FeatureFlagCondition{}, nil), true},
		"pinned variant":      {deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100), Variant: stringPtr("test")}, splitVariants), "test"},
		"full single variant": {deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(100)}, &Variants{Variants: []FlagVariant{{Key: "control", RolloutPercentage: floatPtr(0)}, {Key: "test", RolloutPercentage: floatPtr(100)}}}), "test"},
		"properties don't match": {deviceFlag(FeatureFlagCondition{
			RolloutPercentage: floatPtr(50),
			Properties:        []FlagProperty{{Key: "plan", Type: "person", Operator: "exact", Value: "pro"}},
		}, nil), false},
	} {
		t.Run("hash independent/"+name, func(t *testing.T) {
			value, err := poller.computeFlagLocally(tc.flag, "user-1", nil, nil, Properties{"plan": "free"}, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, value)
		})
	}

	t.Run("group condition still matches", func(t *testing.T) {
		groupTypeIndex := uint8(0)
		flag := deviceFlag(FeatureFlagCondition{RolloutPercentage: floatPtr(50)}, nil)
		flag.Filters.Groups = append(flag.Filters.Groups, FeatureFlagCondition{
			RolloutPercentage:         floatPtr(100),
			AggregationGroupTypeIndex: &groupTypeIndex,
		})
		state := &flagsState{
			flagsByKey: map[string]FeatureFlag{flag.Key: flag},
			groups:     map[string]string{"0": "organization"},
		}
		value, err := poller.computeFlagLocally(
			flag, "user-1", nil, Groups{"organization": "acme"}, nil,
			map[string]Properties{"organization": {}}, nil, state,
		)
		require.NoError(t, err)
		require.Equal(t, true, value)
	})
}
