package posthog

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

type namedVersion string

// Expected results are those of the flags service (property_matching.rs with the semver crate).
func TestMatchPropertySemverLikeTheFlagsService(t *testing.T) {
	for _, tt := range []struct {
		operator string
		filter   interface{}
		version  interface{}
		want     bool
	}{
		// A pre-release sorts below its release.
		{"semver_gte", "2.0.0", "2.0.0-beta.1", false},
		{"semver_gt", "1.2.3-beta.1", "1.2.3", true},
		{"semver_gt", "1.2.3-alpha.2", "1.2.3-alpha.10", true},
		{"semver_gt", "1.2.3-alpha", "1.2.3-alpha.1", true},
		{"semver_gt", "1.2.3-1", "1.2.3-alpha", true},
		{"semver_lt", "1.2.3-alpha", "1.2.3-1", true},
		{"semver_eq", "1.2.3", "1.2.3-alpha", false},
		// Build metadata takes part in the ordering, but not in ranges.
		{"semver_gt", "1.2.3+build.1", "1.2.3+build.2", true},
		{"semver_eq", "1.2.3", "1.2.3+build.7", false},
		{"semver_gt", "1.2.3+1", "1.2.3+01", true},
		{"semver_tilde", "1.2.3+build.7", "1.2.4+other", true},
		{"semver_caret", "1.2.3+build.2", "1.2.3+build.1", true},
		{"semver_wildcard", "1.2.*", "1.2.3+build.1", true},
		// A leading "v", outer whitespace, leading zeros and missing numbers.
		{"semver_eq", "1.2.0", "v1.02", true},
		{"semver_eq", "1.2.0", "v 1.02", true},
		{"semver_eq", "1.2.0", " 1.02\u00a0", true},
		{"semver_eq", "1.2.0", " v1.02 ", false},
		{"semver_gte", "3.8", "3.08", true},
		{"semver_wildcard", "01.*", "1.9.0", true},
		// Numbers, and strings with a type of their own.
		{"semver_eq", "1.2.0", 1.2, true},
		{"semver_tilde", "1.2.0", 1.2, true},
		{"semver_eq", 1.2, "1.2.0", true},
		{"semver_eq", "2", 2, true},
		{"semver_eq", "1.2.3", namedVersion("1.2.3"), true},
		// Tilde and caret pad a short filter value with zeros.
		{"semver_tilde", "1", "1.0.9", true},
		{"semver_tilde", "1", "1.1.0", false},
		{"semver_caret", "0", "0.0.0", true},
		{"semver_caret", "0", "0.0.1", false},
		// A range matches a pre-release only if it names one of the same version.
		{"semver_tilde", "1.2.3", "1.2.4-beta.1", false},
		{"semver_caret", "1.2.3", "1.3.0-beta.1", false},
		{"semver_wildcard", "1.2.*", "1.2.4-beta.1", false},
		{"semver_tilde", "1.2.3-beta.1", "1.2.3-beta.2", true},
		{"semver_tilde", "1.2.3-beta.1", "1.2.4-beta.1", false},
		{"semver_caret", "1.2.3-beta.2", "1.2.3-beta.1", false},
		// Wildcards.
		{"semver_wildcard", "*", "99.0.0", true},
		{"semver_wildcard", "x", "1.2.3-beta.1", false},
		{"semver_wildcard", "1.*.*", "1.9.0", true},
		{"semver_wildcard", "1.X", "2.0.0", false},
		{"semver_tilde", "1.x.x", "1.9.0", true},
		{"semver_tilde", "1.2.*", "1.3.0", false},
		{"semver_caret", "1.2.*", "1.3.0", true},
		{"semver_caret", "0.2.*", "0.3.0", false},
		// Without a wildcard, a wildcard filter is a caret range.
		{"semver_wildcard", "1.2", "1.9.0", true},
		{"semver_wildcard", "1.2", "1.1.0", false},
		{"semver_wildcard", "0", "0.9.0", true},
		{"semver_wildcard", "0.0", "0.1.0", false},
		{"semver_wildcard", float64(1), "1.9.0", true},
		{"semver_wildcard", "1.2.3-beta.1", "1.2.3-beta.2", true},
		// Numbers go up to the largest uint64.
		{"semver_gt", "18446744073709551614.0.0", "18446744073709551615.0.0", true},
		{"semver_caret", "18446744073709551615.0.0", "18446744073709551615.1.0", true},
		{"semver_gt", "1.0.0", "18446744073709551616.0.0", false},
	} {
		t.Run(fmt.Sprintf("%s %v with %v", tt.operator, tt.filter, tt.version), func(t *testing.T) {
			got, err := matchProperty(FlagProperty{Type: "person", Key: "version", Operator: tt.operator, Value: tt.filter}, Properties{"version": tt.version})
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

var semverOperators = []string{"semver_eq", "semver_neq", "semver_gt", "semver_gte", "semver_lt", "semver_lte", "semver_tilde", "semver_caret", "semver_wildcard"}

func TestMatchPropertySemverInvalidPropertyValueDoesNotMatch(t *testing.T) {
	for _, operator := range semverOperators {
		for _, version := range []interface{}{nil, true, []string{"1.2.3"}, "", "not-a-version", "V1.2.3", "1.2.3.4", "1..3", "1.2.", "1.2.3-", "1.2.3-01"} {
			t.Run(fmt.Sprintf("%s %v", operator, version), func(t *testing.T) {
				got, err := matchProperty(FlagProperty{Type: "person", Key: "version", Operator: operator, Value: "1.2.3"}, Properties{"version": version})
				require.NoError(t, err)
				require.False(t, got)
			})
		}
	}
}

func TestMatchPropertySemverInvalidFilterIsInconclusive(t *testing.T) {
	filters := map[string][]interface{}{
		"semver_wildcard": {float64(0), "*.*", "x.1", "1.*.3", "1.2.3.*", "1.2.03-beta", "1-beta", "18446744073709551616.*"},
		"semver_tilde":    {"*", "1.*", "1.*.3", "not-a-range"},
		"semver_caret":    {"*", "1.*", "1.*.3", "not-a-range"},
	}
	for _, operator := range semverOperators {
		for _, filter := range append(filters[operator], nil, true, "", "V1.2.3", "1.2.3-", "1.2.3.4") {
			t.Run(fmt.Sprintf("%s %v", operator, filter), func(t *testing.T) {
				property := FlagProperty{Type: "person", Key: "version", Operator: operator, Value: filter}
				_, err := matchProperty(property, Properties{"version": "1.2.3"})
				requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
				_, err = matchProperty(property, Properties{})
				requireUnresolvedReason(t, err, UnresolvedFlagReasonUnsupportedDefinition)
			})
		}
	}
}

// JSON 0 is the range ^0 and 0.0 is ^0.0, and both decode to float64(0).
func TestSemverWildcardNumericZeroAsksTheServer(t *testing.T) {
	server := newKnownAbsentServer(t, knownAbsentDefinitions(
		flagDefinition("zero-wildcard", flagCondition(100, `{"key": "app_version", "type": "person", "operator": "semver_wildcard", "value": 0}`))))
	c, _, _ := newEvalClient(t, server.server, func(cfg *Config) { cfg.PersonalApiKey = "personal-key" })
	waitForFlagDefinitions(t, c)

	_, err := c.GetFeatureFlag(FeatureFlagPayload{Key: "zero-wildcard", DistinctId: "user-1", PersonProperties: Properties{"app_version": "0.5.0"}})
	require.NoError(t, err)
	require.Len(t, server.requests(), 1)
}

func TestLocalEvaluationKeepsPreReleasesOutOfTheRelease(t *testing.T) {
	server := newKnownAbsentServer(t, knownAbsentDefinitions(
		flagDefinition("needs-2.0", flagCondition(100, `{"key": "app_version", "type": "person", "operator": "semver_gte", "value": "2.0.0"}`))))
	c, _, _ := newEvalClient(t, server.server, func(cfg *Config) { cfg.PersonalApiKey = "personal-key" })
	waitForFlagDefinitions(t, c)

	for version, want := range map[string]bool{"2.0.0": true, "2.0.0-beta.1": false, "2.0.1-beta.1": true, "not-a-version": false} {
		got, err := c.GetFeatureFlag(FeatureFlagPayload{Key: "needs-2.0", DistinctId: "user-1", PersonProperties: Properties{"app_version": version}})
		require.NoError(t, err)
		require.Equal(t, want, got, version)
	}
	require.Empty(t, server.requests(), "no /flags request")
}
