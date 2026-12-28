package posthog

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"

	"io"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	json "github.com/goccy/go-json"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

const (
	// LONG_SCALE is the denominator used to normalize feature flag hash values.
	LONG_SCALE                = 0xfffffffffffffff
	bucketingIdentifierDevice = "device_id"
)

var relativeDateRegex = regexp.MustCompile(`^-?([0-9]+)([hdwmy])$`)

// Common sentinel errors for matchProperty — reused to avoid allocating new
// InconclusiveMatchError structs on every evaluation of flags with missing properties.
var (
	errMissingPropertyValue     = &InconclusiveMatchError{msg: "Can't match properties without a given property value", Reason: UnresolvedFlagReasonMissingContext}
	errInconclusiveMatch        = newInconclusiveSentinels("Can't determine if feature flag is enabled or not with given properties")
	errAmbiguousExactNumber     = &InconclusiveMatchError{msg: "Can't match an integral JSON number locally because Go does not preserve whether it was an integer or float", Reason: UnresolvedFlagReasonUnsupportedDefinition}
	errMissingConditionValue    = &InconclusiveMatchError{msg: "Can't match a known-absent property without a condition value", Reason: UnresolvedFlagReasonUnsupportedDefinition}
	errCohortPropertyValue      = newInconclusiveSentinels("Can't match cohort without a given cohort property value")
	errHoldoutMissingDeviceID   = newInconclusiveSentinels("Can't evaluate a device-bucketed holdout without a device id")
	errHoldoutMissingGroupKey   = newInconclusiveSentinels("Can't evaluate a group flag's holdout without the group key")
	errCohortRequiresServerEval = &RequiresServerEvaluationError{msg: "cohort not found in local cohorts - likely a static cohort that requires server evaluation", Reason: UnresolvedFlagReasonUnsupportedDefinition}

	errConditionFilterWithoutType = &InconclusiveMatchError{msg: "Flag has a condition filter without a usable type", Reason: UnresolvedFlagReasonUnsupportedDefinition}
)

// regexCache caches compiled regexps for flag property matching.
// The set of patterns is bounded by the number of flag conditions (loaded once),
// so this cache grows proportionally and avoids re-compiling on every evaluation.
var regexCache sync.Map // map[string]*flagRegex

// A later matching condition cannot decide the variant while an earlier regex is unresolved.
var errRegexRequiresServer = &RequiresServerEvaluationError{msg: "Regex requires server evaluation", Reason: UnresolvedFlagReasonUnsupportedDefinition}

type flagRegex struct {
	*regexp.Regexp
	asciiClasses bool
}

// getOrCompileRegex caches only patterns whose syntax has shared service semantics.
func getOrCompileRegex(pattern string) (*flagRegex, error) {
	if cached, ok := regexCache.Load(pattern); ok {
		return cached.(*flagRegex), nil
	}
	asciiClasses, err := classifyFlagRegex(pattern)
	if err != nil {
		return nil, err
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// These errors describe invalid shared syntax, not an RE2 capability limit.
		syntaxErr := err.(*syntax.Error)
		if syntaxErr.Code == syntax.ErrMissingRepeatArgument && strings.HasPrefix(syntaxErr.Expr, "{") {
			return nil, errRegexRequiresServer
		}
		switch syntaxErr.Code {
		case syntax.ErrInvalidRepeatSize:
			minimum, maximum, bounded := strings.Cut(syntaxErr.Expr[1:len(syntaxErr.Expr)-1], ",")
			if bounded {
				min, minErr := strconv.ParseUint(minimum, 10, 32)
				max, maxErr := strconv.ParseUint(maximum, 10, 32)
				if minErr == nil && maxErr == nil && min > max {
					return nil, err
				}
			}
			// RE2 also uses this error for its smaller repetition-size limit.
			return nil, errRegexRequiresServer
		case syntax.ErrMissingBracket, syntax.ErrMissingParen, syntax.ErrUnexpectedParen,
			syntax.ErrMissingRepeatArgument, syntax.ErrInvalidCharRange, syntax.ErrTrailingBackslash:
			return nil, err
		default:
			return nil, errRegexRequiresServer
		}
	}
	if hasRepeatedRegexAssertion(parsed) {
		return nil, errRegexRequiresServer
	}
	r, err := regexp.Compile(pattern)
	if err != nil {
		return nil, errRegexRequiresServer
	}
	compiled := &flagRegex{Regexp: r, asciiClasses: asciiClasses}
	// Concurrent stores of the same pattern are harmless.
	regexCache.Store(pattern, compiled)
	return compiled, nil
}

// RE2 shorthands are ASCII-only; Rust's are Unicode-aware (and include vertical tab).
// Nested sets and set operations can compile in RE2 with a different interpretation.
func classifyFlagRegex(pattern string) (asciiClasses bool, err error) {
	inClass := false
	classStart := 0
	classHyphen := false
	for i := 0; i < len(pattern); i++ {
		previousClassHyphen := classHyphen
		classHyphen = false
		switch pattern[i] {
		case '\\':
			i++
			if i == len(pattern) {
				break
			}
			switch pattern[i] {
			case 'd', 'D', 's', 'S', 'w', 'W':
				if inClass && (previousClassHyphen || i+2 < len(pattern) && pattern[i+1] == '-' && pattern[i+2] != ']') {
					return false, errRegexRequiresServer
				}
				asciiClasses = true
			case '<', '>', 'b', 'B':
				// Outside classes, even ASCII boundaries can exhaust the service's
				// backtracking budget. Inside classes, RE2 lacks Rust's backspace.
				return false, errRegexRequiresServer
			case 'x':
				if i+1 < len(pattern) && pattern[i+1] == '{' {
					end := strings.IndexByte(pattern[i+2:], '}')
					if end < 0 {
						return asciiClasses, nil // Let the compiler categorize the malformed escape once.
					}
					i += end + 2
				}
			case 'p', 'P':
				if i+1 < len(pattern) {
					if pattern[i+1] == '{' {
						end := strings.IndexByte(pattern[i+2:], '}')
						if end < 0 {
							return asciiClasses, nil
						}
						i += end + 2
					} else {
						i++
					}
				}
				if inClass && (previousClassHyphen || i+2 < len(pattern) && pattern[i+1] == '-' && pattern[i+2] != ']') {
					return false, errRegexRequiresServer
				}
			case 'A', 'z', 'a', 'f', 'n', 'r', 't', 'v':
			default:
				c := pattern[i]
				if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
					if c == 'q' { // Invalid in both engines.
						return false, &syntax.Error{Code: syntax.ErrInvalidEscape, Expr: `\q`}
					}
					return false, errRegexRequiresServer
				}
			}
		case '[':
			if inClass {
				if strings.HasPrefix(pattern[i:], "[:") {
					if end := strings.Index(pattern[i+2:], ":]"); end >= 0 {
						i += end + 3
						if previousClassHyphen || i+2 < len(pattern) && pattern[i+1] == '-' && pattern[i+2] != ']' {
							return false, errRegexRequiresServer
						}
						continue
					}
				}
				return false, errRegexRequiresServer
			}
			inClass = true
			classStart = i
		case ']':
			if inClass && (i == classStart+1 || i == classStart+2 && pattern[classStart+1] == '^') {
				continue // A leading ] is a literal class member in both engines.
			}
			inClass = false
		case '&', '-', '~':
			if inClass && i+1 < len(pattern) && pattern[i+1] == pattern[i] {
				return false, errRegexRequiresServer
			}
			classHyphen = inClass && pattern[i] == '-' && i > classStart+1 && !(i == classStart+2 && pattern[classStart+1] == '^')
		case '{':
			if !inClass {
				end := i + 1
				for end < len(pattern) && pattern[end] >= '0' && pattern[end] <= '9' {
					end++
				}
				if end == i+1 || end-i > 2 && pattern[i+1] == '0' {
					return false, errRegexRequiresServer
				}
				if end < len(pattern) && pattern[end] == ',' {
					start := end + 1
					end = start
					for end < len(pattern) && pattern[end] >= '0' && pattern[end] <= '9' {
						end++
					}
					if end-start > 1 && pattern[start] == '0' {
						return false, errRegexRequiresServer
					}
				}
				if end == len(pattern) || pattern[end] != '}' {
					return false, errRegexRequiresServer
				}
				// Consume only digits and the optional comma, never search/split the suffix.
				i = end - 1
			}
		}
	}
	return asciiClasses, nil
}

func regexAssertionOnly(r *syntax.Regexp) bool {
	switch r.Op {
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	case syntax.OpCapture, syntax.OpConcat, syntax.OpAlternate:
		for _, sub := range r.Sub {
			if !regexAssertionOnly(sub) {
				return false
			}
		}
		return true
	}
	return false
}

func hasRepeatedRegexAssertion(r *syntax.Regexp) bool {
	switch r.Op {
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		if regexAssertionOnly(r.Sub[0]) {
			return true
		}
	}
	for _, sub := range r.Sub {
		if hasRepeatedRegexAssertion(sub) {
			return true
		}
	}
	return false
}

// flagsState holds the feature flag data that is atomically swapped during updates.
// This provides lock-free reads for the common path (flag evaluation).
type flagsState struct {
	featureFlags            []FeatureFlag
	flagsByKey              map[string]FeatureFlag // pre-built index for O(1) lookup, avoids rebuilding per evaluation
	cohorts                 map[string]PropertyGroup
	groups                  map[string]string
	flagsEtag               string
	propertyMatchingVersion int
	// minimalFlagCalledEvents is the server-controlled gate for minimal
	// $feature_flag_called events, cached from the local-evaluation payload.
	minimalFlagCalledEvents bool
	// projectLocation is the project's timezone for reading dates without an
	// offset. It is UTC when the definitions feed has no timezone this runtime
	// can resolve.
	projectLocation *time.Location
	// definitions is the payload these fields were decoded from, republished to the
	// cache provider on 304 responses.
	definitions json.RawMessage
	// personConditions maps a flag key to the indexes of its conditions with an explicit
	// JSON null aggregation_group_type_index, which target the person even on a flag
	// aggregated by a group.
	personConditions map[string]map[int]struct{}
	// untypedDependencies maps a flag key to a flag in its dependency graph whose
	// definition has an untyped condition filter. It is built with the snapshot so
	// evaluation does not walk the dependency graph on every call.
	untypedDependencies map[string]string
}

// dateContext returns the effective timezone and clock for reading dates in this
// definitions snapshot.
func (state *flagsState) dateContext() dateContext {
	if state == nil {
		return dateContext{location: time.UTC}
	}
	return dateContext{location: state.projectLocation}
}

// conditionAggregation returns the group type index a flag's condition aggregates on, nil
// for the person. A condition without its own aggregation_group_type_index uses the flag's.
func (state *flagsState) conditionAggregation(flag FeatureFlag, conditionIndex int) *uint8 {
	condition := flag.Filters.Groups[conditionIndex]
	if condition.AggregationGroupTypeIndex != nil {
		return condition.AggregationGroupTypeIndex
	}
	if _, person := state.personConditions[flag.Key][conditionIndex]; person {
		return nil
	}
	return flag.Filters.AggregationGroupTypeIndex
}

// FeatureFlagsPoller periodically loads feature flag definitions for local evaluation.
// Applications normally interact with it through Client methods rather than constructing it directly.
type FeatureFlagsPoller struct {
	// firstFeatureFlagRequestFinished is used to log feature flag usage before the first feature flag request is done.
	// After the request the channel get closed.
	firstFeatureFlagRequestFinished chan bool
	shutdown                        chan bool
	shutdownDone                    chan bool
	forceReload                     chan reloadRequest
	// paused skips scheduled polls while the client is disabled. skippedPoll
	// records a skipped poll so resume can catch up once the client is enabled.
	paused      atomic.Bool
	skippedPoll atomic.Bool
	resume      chan struct{}
	// While polling is disabled and no definitions have loaded, reads send on
	// loadRetry to retry the load on the polling goroutine once nextLoadRetryAt
	// has passed. It keeps time.Now's monotonic reading, so wall clock steps
	// do not delay retries.
	loadRetry         chan struct{}
	nextLoadRetryAt   atomic.Pointer[time.Time]
	definitionsLoaded atomic.Bool
	now               func() time.Time
	// startOnce runs either the polling goroutine or, when shutdown comes
	// first, the shutdown that goroutine would have done.
	startOnce sync.Once

	// ctx covers polling work; cancel aborts it when shutdown outlives its deadline.
	ctx    context.Context
	cancel context.CancelFunc
	// closing is set when client shutdown begins, before capture lanes drain, so
	// no fetch or provider call starts while Close waits for them.
	closing atomic.Bool
	// shutdownCtx is the context handed to the cache provider's Shutdown. Written
	// before shutdown is closed, read by the polling goroutine after it observes that.
	shutdownCtx context.Context

	// state holds all flag-related data using atomic pointer for lock-free reads
	state atomic.Pointer[flagsState]

	personalApiKey string
	// workloadTokens, when set, supplies the definitions request's credential
	// in place of personalApiKey.
	workloadTokens *workloadTokenSource
	projectApiKey  string
	localEvalUrl   *url.URL
	// Logger receives poller warnings and errors.
	Logger Logger
	// Endpoint is the PostHog API host used by the poller.
	Endpoint string
	http     http.Client
	// nextPollTick is nil when automatic polling is disabled.
	nextPollTick  func() time.Duration
	flagTimeout   time.Duration
	decider       decider
	disableGeoIP  bool
	cacheProvider FlagDefinitionCacheProvider
	// cacheProviderTimeout bounds how long the poller waits for each cache
	// provider call, including Shutdown.
	cacheProviderTimeout time.Duration
	cacheProviderCalls   cacheProviderCalls

	// warnedUnresolvableFlags maps each flag key already warned about as never locally
	// resolvable to the definition it was warned about at.
	warnedUnresolvableMu    sync.Mutex
	warnedUnresolvableFlags map[string]unresolvableFlagFingerprint
}

type unresolvableFlagFingerprint struct {
	reason     UnresolvedFlagReason
	definition [sha1.Size]byte
}

// FeatureFlag is a feature flag definition returned by the local evaluation endpoint.
type FeatureFlag struct {
	// Key is the feature flag key.
	Key string `json:"key"`
	// EvaluationRuntime is the flag's configured runtime, or nil when unknown.
	EvaluationRuntime *string `json:"evaluation_runtime"`
	// RolloutPercentage is the top-level rollout percentage, when configured.
	RolloutPercentage *float64 `json:"rollout_percentage"`
	// Active reports whether the flag is active.
	Active bool `json:"active"`
	// Filters contains matching conditions, variants, and payloads.
	Filters Filter `json:"filters"`
	// EnsureExperienceContinuity indicates that the flag requires server-side continuity checks.
	EnsureExperienceContinuity *bool `json:"ensure_experience_continuity"`
	// BucketingIdentifier optionally selects the property used for hash bucketing.
	BucketingIdentifier *string `json:"bucketing_identifier"`
	// HasExperiment reports whether the flag is linked to an experiment.
	// Nil when the server does not send it (older deployments).
	HasExperiment *bool `json:"has_experiment"`
}

// Filter contains the targeting rules, variants, and payloads for a FeatureFlag.
type Filter struct {
	// AggregationGroupTypeIndex identifies the group type for group-targeted flags.
	AggregationGroupTypeIndex *uint8 `json:"aggregation_group_type_index"`
	// Groups contains the ordered condition groups to evaluate.
	Groups []FeatureFlagCondition `json:"groups"`
	// EarlyExit, when true, stops local condition evaluation and returns a
	// definitive disabled result as soon as a condition group matches its
	// property filters (or has none) but the rollout percentage excludes the
	// user, instead of falling through to later condition groups.
	EarlyExit bool `json:"early_exit"`
	// Multivariate contains variant definitions for multivariate flags.
	Multivariate *Variants `json:"multivariate"`
	// Holdout contains the experiment holdout configuration, when the flag has one.
	Holdout *Holdout `json:"holdout"`
	// FeatureEnrollment marks an early-access feature flag. The person's opt-in, stored in
	// the person property `$feature_enrollment/<flag key>`, decides the flag before
	// holdouts and release conditions.
	FeatureEnrollment bool `json:"feature_enrollment"`
	// Payloads maps flag values or variant keys to raw JSON payloads.
	Payloads map[string]json.RawMessage `json:"payloads"`
	// DecodedPayloads holds pre-decoded string versions of Payloads.
	// Built once at flag load time to avoid per-evaluation json.Unmarshal / unquoting.
	DecodedPayloads map[string]string `json:"-"`
	// VariantLookupTable is pre-computed at flag load time to avoid per-evaluation
	// slice allocation for multivariate flags.
	VariantLookupTable []FlagVariantMeta `json:"-"`
}

// Variants contains all variants configured for a multivariate feature flag.
type Variants struct {
	// Variants is the ordered list of possible flag variants.
	Variants []FlagVariant `json:"variants"`
}

// Holdout is the experiment holdout configuration attached to a feature flag.
// Identifiers inside the holdout are excluded from the flag's release conditions
// and resolve to the synthetic variant "holdout-<id>".
type Holdout struct {
	// ID identifies the holdout. It is rendered into the synthetic variant key.
	ID interface{} `json:"id"`
	// ExclusionPercentage is the share of identifiers held out, from 0 to 100.
	ExclusionPercentage *float64 `json:"exclusion_percentage"`
}

// FlagVariant describes one multivariate feature flag variant.
type FlagVariant struct {
	// Key is the stable variant key returned by flag evaluation.
	Key string `json:"key"`
	// Name is the display name for the variant.
	Name string `json:"name"`
	// RolloutPercentage is the percentage allocated to this variant.
	RolloutPercentage *float64 `json:"rollout_percentage"`
}

// FeatureFlagCondition describes one condition group for a feature flag.
type FeatureFlagCondition struct {
	// Properties are the targeting rules in this condition group.
	Properties []FlagProperty `json:"properties"`
	// RolloutPercentage is the rollout percentage for this condition group.
	RolloutPercentage *float64 `json:"rollout_percentage"`
	// Variant is the variant key forced by this condition group, when any.
	Variant *string `json:"variant"`
	// AggregationGroupTypeIndex identifies the group type for this condition group.
	AggregationGroupTypeIndex *uint8 `json:"aggregation_group_type_index"`
}

// FlagProperty describes one property matcher in a feature flag or cohort condition.
type FlagProperty struct {
	// Key is the property key to read.
	Key string `json:"key"`
	// Operator is the comparison operator, such as exact, is_not, or regex.
	Operator string `json:"operator"`
	// Value is the comparison value for Operator.
	Value interface{} `json:"value"`
	// Type is the property source. Supported values include "person", "group", "cohort", and "flag".
	// An omitted, null, or empty type is unsupported.
	Type string `json:"type"`
	// Negation inverts the property match when true.
	Negation bool `json:"negation"`
	// DependencyChain tracks feature flag dependencies while evaluating nested flag properties.
	DependencyChain []string `json:"dependency_chain"`
	// GroupTypeIndex is the group type a "group" filter reads. When nil, the filter
	// reads the group type its condition aggregates on.
	GroupTypeIndex *int `json:"group_type_index,omitempty"`
}

// PropertyGroup describes a nested property group used by cohorts and flag conditions.
type PropertyGroup struct {
	// Type is the boolean operator joining Values, such as AND or OR.
	Type string `json:"type"`
	// Values contains nested PropertyGroup values or FlagProperty values.
	Values []any `json:"values"`
	// ParsedValues holds pre-parsed typed values from Values.
	// Built once at flag load time to avoid reconstructing FlagProperty/PropertyGroup
	// from map[string]any on every cohort evaluation.
	ParsedValues []parsedPropertyValue `json:"-"`
}

// parsedPropertyValue is a union holding either a nested PropertyGroup or a FlagProperty.
// Exactly one field is set. Avoids per-evaluation type assertion and reconstruction.
type parsedPropertyValue struct {
	IsGroup  bool
	Group    PropertyGroup
	Property FlagProperty
}

// conditionFilterUsesKnownAbsent reports whether a condition's filter of filterType
// reads the properties of the condition's aggregation, so that aggregation's
// known-absent keys apply to it. A group filter here has no group_type_index of
// another group type, so it uses the keys of the group its condition aggregates on,
// the same group whose properties it reads. No other filter type, such as
// person_metadata or an untyped filter, resolves from a listing.
func conditionFilterUsesKnownAbsent(filterType string, aggregationGroupTypeIndex *uint8) bool {
	switch filterType {
	case "person":
		return aggregationGroupTypeIndex == nil
	case "group":
		return aggregationGroupTypeIndex != nil
	}
	return false
}

// FlagVariantMeta is a precomputed hash range for a feature flag variant.
type FlagVariantMeta struct {
	// ValueMin is the inclusive lower bound of the normalized hash range.
	ValueMin float64
	// ValueMax is the exclusive upper bound of the normalized hash range.
	ValueMax float64
	// Key is the variant key for this hash range.
	Key string
}

// FeatureFlagsResponse is the wire-format response from the local evaluation endpoint.
type FeatureFlagsResponse struct {
	// Flags contains feature flag definitions for local evaluation.
	Flags []FeatureFlag `json:"flags"`
	// GroupTypeMapping maps group type indexes to group type names.
	GroupTypeMapping *map[string]string `json:"group_type_mapping"`
	// Cohorts contains cohort definitions referenced by local feature flags.
	Cohorts map[string]PropertyGroup `json:"cohorts"`
	// MinimalFlagCalledEvents reports whether the server enabled minimal
	// $feature_flag_called events for this project. The server sends it only
	// when the gate is on; absence means full events.
	MinimalFlagCalledEvents bool `json:"minimal_flag_called_events"`
}

// DecideRequestData is the legacy wire-format request body for flag decide calls.
type DecideRequestData struct {
	// ApiKey is the PostHog project API key.
	ApiKey string `json:"api_key"`
	// DistinctId is the user distinct ID to evaluate flags for.
	DistinctId string `json:"distinct_id"`
	// Groups contains group identifiers for group-targeted flags.
	Groups Groups `json:"groups"`
	// PersonProperties overrides person properties for this evaluation.
	PersonProperties Properties `json:"person_properties"`
	// GroupProperties overrides group properties for this evaluation, keyed by group type.
	GroupProperties map[string]Properties `json:"group_properties"`
}

// DecideResponse is the legacy wire-format response body for flag decide calls.
type DecideResponse struct {
	// FeatureFlags contains evaluated flag values keyed by flag key.
	FeatureFlags map[string]interface{} `json:"featureFlags"`
	// FeatureFlagPayloads contains raw payloads keyed by flag key.
	FeatureFlagPayloads map[string]json.RawMessage `json:"featureFlagPayloads"`
}

// UnresolvedFlagReason explains why local evaluation could not resolve a flag.
// Experience continuity and unsupported definitions come from the flag's
// definition, missing context from the evaluation call, and unresolved
// dependencies from a flag the definition depends on.
type UnresolvedFlagReason string

const (
	// UnresolvedFlagReasonExperienceContinuity means the flag has experience continuity
	// enabled, which local evaluation never resolves.
	UnresolvedFlagReasonExperienceContinuity UnresolvedFlagReason = "experience_continuity"
	// UnresolvedFlagReasonUnsupportedDefinition means the flag uses something local
	// evaluation does not support, such as a static cohort, an unknown operator, a
	// malformed value, or a missing or circular flag dependency.
	UnresolvedFlagReasonUnsupportedDefinition UnresolvedFlagReason = "unsupported_definition"
	// UnresolvedFlagReasonUnresolvedDependency means a flag this flag depends on has a
	// loaded definition but local evaluation could not resolve it.
	UnresolvedFlagReasonUnresolvedDependency UnresolvedFlagReason = "unresolved_dependency"
	// UnresolvedFlagReasonMissingContext means the call did not pass a property, group
	// property or device id the flag needs, or passed it in a form local evaluation
	// cannot use.
	UnresolvedFlagReasonMissingContext UnresolvedFlagReason = "missing_context"
)

// unresolvedFlagReasons lists the reasons in the order the spec reports them when
// more than one cause applies, so every SDK reports the same reason whatever order
// it inspects the filters in.
var unresolvedFlagReasons = [...]UnresolvedFlagReason{
	UnresolvedFlagReasonExperienceContinuity,
	UnresolvedFlagReasonUnsupportedDefinition,
	UnresolvedFlagReasonUnresolvedDependency,
	UnresolvedFlagReasonMissingContext,
}

func unresolvedReasonRank(reason UnresolvedFlagReason) int {
	for rank, candidate := range unresolvedFlagReasons {
		if candidate == reason {
			return rank
		}
	}
	return len(unresolvedFlagReasons)
}

// pickUnresolvedReason returns whichever of current and next comes first in the spec
// order. An empty current means no reason was recorded yet.
func pickUnresolvedReason(current, next UnresolvedFlagReason) UnresolvedFlagReason {
	if next == "" {
		// An error raised without a reason still leaves the flag unresolved, and the
		// loops treat an empty reason as "nothing was inconclusive".
		next = UnresolvedFlagReasonUnsupportedDefinition
	}
	if current == "" || unresolvedReasonRank(next) < unresolvedReasonRank(current) {
		return next
	}
	return current
}

// unresolvedReasonOf returns the reason an inconclusive or server-required error carries.
func unresolvedReasonOf(err error) (UnresolvedFlagReason, bool) {
	switch e := err.(type) {
	case *InconclusiveMatchError:
		return pickUnresolvedReason("", e.Reason), true
	case *RequiresServerEvaluationError:
		return pickUnresolvedReason("", e.Reason), true
	}
	return "", false
}

// inconclusiveSentinels holds one shared error per reason, so that merging reasons
// does not allocate on every evaluation.
type inconclusiveSentinels [len(unresolvedFlagReasons)]*InconclusiveMatchError

func newInconclusiveSentinels(msg string) *inconclusiveSentinels {
	var sentinels inconclusiveSentinels
	for rank, reason := range unresolvedFlagReasons {
		sentinels[rank] = &InconclusiveMatchError{msg: msg, Reason: reason}
	}
	return &sentinels
}

func (s *inconclusiveSentinels) withReason(reason UnresolvedFlagReason) *InconclusiveMatchError {
	rank := unresolvedReasonRank(reason)
	if rank == len(s) {
		rank = unresolvedReasonRank(UnresolvedFlagReasonUnsupportedDefinition)
	}
	return s[rank]
}

// InconclusiveMatchError indicates that local evaluation could not conclusively match a condition.
type InconclusiveMatchError struct {
	msg string
	// Reason is why local evaluation could not resolve the flag.
	Reason UnresolvedFlagReason
}

// Error returns the inconclusive match message.
func (e *InconclusiveMatchError) Error() string {
	return e.msg
}

// RequiresServerEvaluationError is returned when feature flag evaluation
// requires server-side data that is not available locally (e.g., static cohorts,
// experience continuity). This error should propagate immediately to trigger
// API fallback, unlike InconclusiveMatchError which allows trying other conditions.
type RequiresServerEvaluationError struct {
	msg string
	// Reason is why local evaluation could not resolve the flag.
	Reason UnresolvedFlagReason
}

// Error returns the reason server-side evaluation is required.
func (e *RequiresServerEvaluationError) Error() string {
	return e.msg
}

// withReason returns e, or a copy of it when reason outranks the reason e carries.
func (e *RequiresServerEvaluationError) withReason(reason UnresolvedFlagReason) *RequiresServerEvaluationError {
	merged := pickUnresolvedReason(reason, e.Reason)
	if merged == e.Reason {
		return e
	}
	return &RequiresServerEvaluationError{msg: e.msg, Reason: merged}
}

// isServerEvalError returns true if err is a RequiresServerEvaluationError.
// Uses type assertion instead of errors.As to avoid pointer-variable heap escapes.
func isServerEvalError(err error) bool {
	_, ok := err.(*RequiresServerEvaluationError)
	return ok
}

// isInconclusiveError returns true if err is an InconclusiveMatchError.
func isInconclusiveError(err error) bool {
	_, ok := err.(*InconclusiveMatchError)
	return ok
}

// FeatureFlagResult represents the result of a feature flag evaluation,
// containing both the flag value and its payload.
type FeatureFlagResult struct {
	// Key is the feature flag key that was evaluated
	Key string

	// Enabled indicates whether the feature flag evaluation determined
	// the flag to be in an enabled state.
	Enabled bool

	// RawPayload is the serialized JSON payload associated with the flag variant.
	// Nil if no payload is configured, or if the configured payload is not valid
	// JSON, in which case the SDK logs a warning and reports no payload.
	// Use GetPayloadAs to unmarshal the payload into a specific type.
	RawPayload *string

	// Variant is the variant key if this is a multivariate flag.
	// Nil for boolean flags.
	Variant *string

	// payloadStore and variantStore hold the actual string values so that
	// RawPayload/Variant can point into the same allocation as the struct itself,
	// avoiding separate heap escapes for the *string pointers.
	payloadStore string
	variantStore string
}

// GetPayloadAs unmarshals the JSON payload into the provided type.
// Returns an error if the payload is empty or cannot be unmarshaled.
func (r *FeatureFlagResult) GetPayloadAs(v interface{}) error {
	if r.RawPayload == nil || *r.RawPayload == "" {
		return errors.New("no payload available")
	}
	return json.Unmarshal([]byte(*r.RawPayload), v)
}

// evaluateFlagDependency evaluates a flag dependency property according to the dependency chain algorithm
func (poller *FeatureFlagsPoller) evaluateFlagDependency(
	property FlagProperty,
	flagsByKey map[string]FeatureFlag,
	evaluationCache map[string]interface{},
	inputs *flagEvaluationInputs,
	snapshots ...*flagsState,
) (bool, error) {
	state := poller.evaluationState(snapshots)
	if flagsByKey == nil || evaluationCache == nil || inputs == nil {
		// Cannot evaluate flag dependencies without required context
		return false, &InconclusiveMatchError{
			msg:    fmt.Sprintf("Cannot evaluate flag dependency on '%s' without flagsByKey and evaluationCache", property.Key),
			Reason: UnresolvedFlagReasonUnsupportedDefinition,
		}
	}

	// A problem in the definitions of the chain outranks a dependency that is only
	// inconclusive, so check the whole chain before evaluating any of it.
	if err := flagDependencyDefinitionError(property, flagsByKey); err != nil {
		if property.DependencyChain != nil && len(property.DependencyChain) == 0 && poller.Logger != nil {
			poller.Logger.Debugf("Circular dependency detected for flag: %s", property.Key)
		}
		return false, err
	}
	dependencyChain := property.DependencyChain

	// A dependency the service can't parse leaves the dependent unresolved, even when
	// the referenced flag is inactive.
	for _, depFlagKey := range dependencyChain {
		if flagHasConditionFilterWithoutType(flagsByKey[depFlagKey]) {
			return false, untypedDependencyError(depFlagKey)
		}
	}

	// A group flag that only targets a group that isn't supplied is false whatever its
	// prerequisites resolve to, so they aren't evaluated.
	if poller.dependencyOnlyTargetsMissingGroup(flagsByKey[property.Key], inputs, state) {
		evaluationCache[property.Key] = false
		return checkFlagDependencyValue(property.Value, false)
	}

	// Once recursion stops at the guard the evaluation is inconclusive, so no more
	// dependencies are evaluated.
	if inputs.dependencyDepthLimitReached {
		return false, errDependencyDepthLimit
	}

	// Evaluate all dependencies in the chain order
	for _, depFlagKey := range dependencyChain {
		if cached, exists := evaluationCache[depFlagKey]; exists {
			if serverErr, ok := cached.(*RequiresServerEvaluationError); ok {
				return false, serverErr
			}
			continue
		}

		depFlag := flagsByKey[depFlagKey]
		// Check if the flag is active (same check as in computeFlagLocally)
		if !depFlag.Active {
			evaluationCache[depFlagKey] = false
		} else {
			// Dependencies must preserve the same server boundary as direct evaluation.
			if depFlag.EnsureExperienceContinuity != nil && *depFlag.EnsureExperienceContinuity {
				evaluationCache[depFlagKey] = nil
				return false, &InconclusiveMatchError{msg: "Flag dependency has experience continuity enabled", Reason: UnresolvedFlagReasonUnresolvedDependency}
			}
			// A cycle the dependency chains don't report, or a malformed chain, would
			// otherwise recurse without bound.
			if inputs.dependencyDepth >= maxFlagDependencyDepth {
				inputs.dependencyDepthLimitReached = true
				return false, errDependencyDepthLimit
			}
			// Evaluate the dependency as if it were evaluated directly with the same inputs,
			// so it uses its own aggregation, properties and bucketing identifier.
			inputs.dependencyDepth++
			result, err := poller.computeFlagFromInputs(depFlag, inputs, evaluationCache, state)
			inputs.dependencyDepth--
			if err != nil {
				// Preserve server-required errors on repeated references instead of
				// reducing them to a cached inconclusive value that cohorts can negate.
				if isServerEvalError(err) {
					serverErr := &RequiresServerEvaluationError{
						msg:    fmt.Sprintf("Cannot evaluate flag dependency '%s': %s", depFlagKey, err.Error()),
						Reason: UnresolvedFlagReasonUnresolvedDependency,
					}
					evaluationCache[depFlagKey] = serverErr
					return false, serverErr
				}
				evaluationCache[depFlagKey] = nil
				return false, &InconclusiveMatchError{
					msg:    fmt.Sprintf("Cannot evaluate flag dependency '%s': %s", depFlagKey, err.Error()),
					Reason: UnresolvedFlagReasonUnresolvedDependency,
				}
			}
			evaluationCache[depFlagKey] = result
		}
	}

	// Check if the dependency result matches the expected value and operator
	cachedResult, exists := evaluationCache[property.Key]
	if serverErr, ok := cachedResult.(*RequiresServerEvaluationError); ok {
		return false, serverErr
	}
	if exists && cachedResult != nil {
		match, err := checkFlagDependencyValue(property.Value, cachedResult)
		if err != nil {
			return false, err
		}
		return match, nil
	}

	// The main dependency couldn't be evaluated. A key missing from its own chain is
	// malformed server data rather than an unresolved dependency.
	reason := UnresolvedFlagReasonUnresolvedDependency
	if !exists {
		reason = UnresolvedFlagReasonUnsupportedDefinition
	}
	return false, &InconclusiveMatchError{
		msg:    fmt.Sprintf("Flag dependency '%s' could not be evaluated for value comparison", property.Key),
		Reason: reason,
	}
}

// dependencyOnlyTargetsMissingGroup reports an active referenced flag without experience
// continuity or feature enrollment that is aggregated by a group type without a usable
// key, whose conditions all aggregate on that group and whose holdout excludes no one.
// Evaluated directly, such a flag skips every condition and is false.
func (poller *FeatureFlagsPoller) dependencyOnlyTargetsMissingGroup(flag FeatureFlag, inputs *flagEvaluationInputs, state *flagsState) bool {
	flagAggregation := flag.Filters.AggregationGroupTypeIndex
	if !flag.Active || flag.Filters.FeatureEnrollment || flagAggregation == nil || (flag.EnsureExperienceContinuity != nil && *flag.EnsureExperienceContinuity) || flagHasConditionFilterWithoutType(flag) {
		return false
	}
	if !inputs.flagGroupKeyIsMissing(flag, state) || holdoutExcludesAnyone(flag) {
		return false
	}
	for i := range flag.Filters.Groups {
		if !uint8PtrEqual(state.conditionAggregation(flag, i), flagAggregation) {
			return false
		}
	}
	return true
}

// flagDependencyDefinitionError reports a flag dependency filter that local evaluation
// cannot use whatever the call passes. Evaluation and the load-time warning share it so
// they agree on which dependencies are unsupported.
func flagDependencyDefinitionError(property FlagProperty, flagsByKey map[string]FeatureFlag) error {
	switch {
	case property.Value == nil:
		return &InconclusiveMatchError{msg: fmt.Sprintf("Cannot evaluate flag dependency on '%s' without a value", property.Key), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	case property.Operator != "flag_evaluates_to":
		return &InconclusiveMatchError{msg: fmt.Sprintf("Unsupported operator '%s' for flag dependency '%s'", property.Operator, property.Key), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	case property.DependencyChain == nil:
		return &InconclusiveMatchError{msg: fmt.Sprintf("Flag dependency property for '%s' is missing required 'dependency_chain' field", property.Key), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	case len(property.DependencyChain) == 0:
		// The server sends an empty chain for a circular dependency.
		return &InconclusiveMatchError{msg: fmt.Sprintf("Circular dependency detected for flag '%s'", property.Key), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	}
	return dependencyChainDefinitionError(property.DependencyChain, flagsByKey)
}

// dependencyChainDefinitionError reports a dependency with no loaded definition.
func dependencyChainDefinitionError(dependencyChain []string, flagsByKey map[string]FeatureFlag) error {
	for _, depFlagKey := range dependencyChain {
		if _, flagExists := flagsByKey[depFlagKey]; !flagExists {
			return &InconclusiveMatchError{
				msg:    fmt.Sprintf("Cannot evaluate flag dependency '%s' - flag not found in local flags", depFlagKey),
				Reason: UnresolvedFlagReasonUnsupportedDefinition,
			}
		}
	}
	return nil
}

// checkFlagDependencyValue checks if a flag dependency result matches the expected value and operator
func checkFlagDependencyValue(expectedValue interface{}, actualResult interface{}) (bool, error) {
	// String variant case - check for exact match or boolean true
	if actualStr, ok := actualResult.(string); ok && len(actualStr) > 0 {
		if expectedBool, ok := expectedValue.(bool); ok {
			// Any variant matches boolean true
			return expectedBool, nil
		} else if expectedStr, ok := expectedValue.(string); ok {
			// variants are case-sensitive, hence our comparison is too
			return actualStr == expectedStr, nil
		} else {
			return false, nil
		}
	}

	// Boolean case - must match expected boolean value
	if actualBool, ok := actualResult.(bool); ok {
		if expectedBool, ok := expectedValue.(bool); ok {
			return actualBool == expectedBool, nil
		}
	}

	// Default case
	return false, nil
}

func newFeatureFlagsPoller(
	projectApiKey string,
	personalApiKey string,
	logger Logger,
	endpoint string,
	httpClient http.Client,
	// nextPollTick returns the delay before each automatic poll; nil disables polling.
	nextPollTick func() time.Duration,
	flagTimeout time.Duration,
	decider decider,
	disableGeoIP bool,
	cacheProvider FlagDefinitionCacheProvider,
) (*FeatureFlagsPoller, error) {
	poller, err := newStoppedFeatureFlagsPoller(projectApiKey, personalApiKey, logger, endpoint, httpClient,
		nextPollTick, flagTimeout, decider, disableGeoIP, cacheProvider)
	if err != nil {
		return nil, err
	}
	poller.start()
	return poller, nil
}

// newStoppedFeatureFlagsPoller builds a poller that loads nothing until start.
func newStoppedFeatureFlagsPoller(
	projectApiKey string,
	personalApiKey string,
	logger Logger,
	endpoint string,
	httpClient http.Client,
	nextPollTick func() time.Duration,
	flagTimeout time.Duration,
	decider decider,
	disableGeoIP bool,
	cacheProvider FlagDefinitionCacheProvider,
) (*FeatureFlagsPoller, error) {
	localEvaluationEndpoint := "/flags/definitions"
	localEvalURL, err := url.Parse(endpoint + localEvaluationEndpoint)
	if err != nil {
		return nil, fmt.Errorf("creating local evaluation URL - %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	poller := FeatureFlagsPoller{
		firstFeatureFlagRequestFinished: make(chan bool),
		shutdown:                        make(chan bool),
		shutdownDone:                    make(chan bool),
		forceReload:                     make(chan reloadRequest),
		resume:                          make(chan struct{}, 1),
		loadRetry:                       make(chan struct{}, 1),
		ctx:                             ctx,
		cancel:                          cancel,
		personalApiKey:                  personalApiKey,
		projectApiKey:                   projectApiKey,
		localEvalUrl:                    localEvalURL,
		Logger:                          logger,
		Endpoint:                        endpoint,
		http:                            httpClient,
		nextPollTick:                    nextPollTick,
		flagTimeout:                     flagTimeout,
		decider:                         decider,
		disableGeoIP:                    disableGeoIP,
		cacheProvider:                   cacheProvider,
		cacheProviderTimeout:            defaultCacheProviderTimeout,
	}

	return &poller, nil
}

// start begins loading and polling flag definitions. Only the first call, or
// a shutdownPoller that comes first, has any effect.
func (poller *FeatureFlagsPoller) start() {
	poller.startOnce.Do(func() { go poller.run() })
}

func (poller *FeatureFlagsPoller) run() {
	defer close(poller.shutdownDone)

	failedLoads := 0
	// fetch loads definitions and, while polling is disabled, schedules the
	// next read-triggered retry after a failed load.
	fetch := func() error {
		err := poller.fetchNewFeatureFlags()
		if poller.nextPollTick == nil && !poller.definitionsLoaded.Load() {
			failedLoads++
			next := poller.clock().Add(loadRetryBackoff(failedLoads))
			poller.nextLoadRetryAt.Store(&next)
		}
		return err
	}

	_ = fetch()
	close(poller.firstFeatureFlagRequestFinished)

	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
		}
	}
	for {
		var tick <-chan time.Time
		if poller.nextPollTick != nil {
			if timer == nil {
				timer = time.NewTimer(poller.nextPollTick())
			}
			tick = timer.C
		}
		select {
		case <-poller.shutdown:
			stopTimer()
			poller.shutdownCacheProvider(poller.shutdownCtx)
			return
		case req := <-poller.forceReload:
			stopTimer()
			req.finish(fetch())
		case <-poller.loadRetry:
			// Rechecked because a read may queue a signal while a load is running.
			if poller.loadRetryDue() && !poller.paused.Load() {
				_ = fetch()
			}
		case <-poller.resume:
			// Keep the running timer unless a poll was skipped, so frequent
			// Disable/Enable calls cannot keep postponing the next poll.
			if !poller.paused.Load() && poller.skippedPoll.Swap(false) {
				stopTimer()
				_ = poller.fetchNewFeatureFlags()
			}
		case <-tick:
			timer = nil
			if poller.paused.Load() {
				poller.skippedPoll.Store(true)
			} else {
				_ = poller.fetchNewFeatureFlags()
			}
		}
	}
}

// loadRetryBackoff is the wait after the given number of failed loads before
// a read retries: 5s, doubling, at most 60s.
func loadRetryBackoff(failedLoads int) time.Duration {
	const maxBackoff = 60 * time.Second
	backoff := 5 * time.Second
	for i := 1; i < failedLoads && backoff < maxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, maxBackoff)
}

// loadRetryDue reports whether polling is disabled, no definitions have loaded
// yet, and the retry backoff has passed.
func (poller *FeatureFlagsPoller) loadRetryDue() bool {
	if poller.nextPollTick != nil || poller.definitionsLoaded.Load() {
		return false
	}
	next := poller.nextLoadRetryAt.Load()
	return next == nil || !poller.clock().Before(*next)
}

// clock returns the current time; pollers built without a clock use time.Now.
func (poller *FeatureFlagsPoller) clock() time.Time {
	if poller.now == nil {
		return time.Now()
	}
	return poller.now()
}

// retryFailedLoad asks the polling goroutine to retry a failed load when one is
// due, without waiting for it. Reads call it while polling is disabled.
func (poller *FeatureFlagsPoller) retryFailedLoad() {
	select {
	case <-poller.firstFeatureFlagRequestFinished:
	default:
		return
	}
	if !poller.loadRetryDue() {
		return
	}
	select {
	case poller.loadRetry <- struct{}{}:
	default:
	}
}

// fetchNewFeatureFlags refreshes the local feature flag definitions used for local
// evaluation. These should not be confused with the feature flags fetched from the
// flags API.
func (poller *FeatureFlagsPoller) fetchNewFeatureFlags() error {
	if poller.shuttingDown() {
		return ErrClosed
	}
	if poller.cacheProvider == nil {
		return poller.fetchFlagDefinitions(false)
	}

	// Cache-only readers must not claim fetch leadership they cannot use.
	if !poller.canFetchDefinitions() {
		if poller.loadFlagDefinitionsFromCache() {
			return nil
		}
		return errNoCachedFlagDefinitions
	}

	shouldFetch, err := callCacheProvider(poller, poller.ctx, time.Time{}, poller.cacheProvider.ShouldFetchFlagDefinitions)
	if poller.shuttingDown() {
		return ErrClosed
	}
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider ShouldFetchFlagDefinitions failed, fetching from the API: %s", err)
		shouldFetch = true
	}

	if !shouldFetch {
		if poller.loadFlagDefinitionsFromCache() {
			return nil
		}

		if poller.shuttingDown() {
			return ErrClosed
		}
		if poller.state.Load() != nil {
			return nil
		}

		// Without definitions local evaluation is impossible, so fetch anyway.
		poller.Logger.Debugf("[FEATURE FLAGS] No definitions cached or in memory, fetching from the API")
	}

	return poller.fetchFlagDefinitions(shouldFetch)
}

// shuttingDown reports whether shutdown has started or polling work was
// cancelled by a shutdown that outlived its deadline. No fetch or provider call
// may start after that.
func (poller *FeatureFlagsPoller) shuttingDown() bool {
	if poller.closing.Load() {
		return true
	}
	select {
	case <-poller.shutdown:
		return true
	default:
		return poller.ctx.Err() != nil
	}
}

// loadFlagDefinitionsFromCache applies cached definitions and reports whether any
// were loaded.
func (poller *FeatureFlagsPoller) loadFlagDefinitionsFromCache() bool {
	data, err := callCacheProvider(poller, poller.ctx, time.Time{}, poller.cacheProvider.GetFlagDefinitions)
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider GetFlagDefinitions failed: %s", err)
		return false
	}
	if data == nil {
		return false
	}
	decoded, err := decodeFlagDefinitions(data)
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider returned unusable flag definitions: %s", err)
		return false
	}
	if decoded.Flags == nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider returned definitions without flags, treating as a miss")
		return false
	}
	for i, flag := range decoded.Flags {
		if flag.Key == "" {
			poller.Logger.Errorf("[FEATURE FLAGS] Cache provider returned a flag without a key at index %d, treating as a miss", i)
			return false
		}
	}

	// The ETag is dropped: a later conditional request must not be answered with 304
	// against an ETag whose payload this instance no longer holds.
	poller.applyFlagDefinitions(data, decoded, "")
	poller.Logger.Debugf("[FEATURE FLAGS] Loaded %d flag definitions from the external cache", len(decoded.Flags))
	return true
}

// flagDefinitions is the SDK's decoded view of a definition snapshot. The original
// JSON is retained separately for cache publication.
type flagDefinitions struct {
	FeatureFlagsResponse
	// Only 2 enables explicit matching; missing and unknown versions stay legacy.
	PropertyMatchingVersion int `json:"property_matching_version"`
	// Timezone is the raw top-level project timezone. Decoding it separately keeps
	// non-string values from failing the load.
	Timezone json.RawMessage `json:"timezone"`
	// personConditions is flagsState.personConditions.
	personConditions map[string]map[int]struct{}
}

// decodeFlagDefinitions rejects payloads that would crash preprocessing.
func decodeFlagDefinitions(data json.RawMessage) (flagDefinitions, error) {
	var decoded flagDefinitions
	if err := json.Unmarshal(data, &decoded); err != nil {
		return flagDefinitions{}, err
	}
	for _, flag := range decoded.Flags {
		if err := validateVariants(flag); err != nil {
			return flagDefinitions{}, err
		}
	}
	personConditions, err := findPersonConditions(data, decoded.Flags)
	if err != nil {
		return flagDefinitions{}, err
	}
	decoded.personConditions = personConditions
	return decoded, nil
}

// findPersonConditions finds the conditions whose aggregation_group_type_index is an
// explicit JSON null, which decoding into a pointer can't tell from an omitted one.
func findPersonConditions(data json.RawMessage, flags []FeatureFlag) (map[string]map[int]struct{}, error) {
	var aggregations struct {
		Flags []struct {
			Filters struct {
				Groups []struct {
					AggregationGroupTypeIndex json.RawMessage `json:"aggregation_group_type_index"`
				} `json:"groups"`
			} `json:"filters"`
		} `json:"flags"`
	}
	if err := json.Unmarshal(data, &aggregations); err != nil {
		return nil, err
	}
	var personConditions map[string]map[int]struct{}
	for i, flag := range aggregations.Flags {
		if i >= len(flags) {
			break
		}
		for j, condition := range flag.Filters.Groups {
			if !bytes.Equal(bytes.TrimSpace(condition.AggregationGroupTypeIndex), []byte("null")) {
				continue
			}
			if personConditions == nil {
				personConditions = map[string]map[int]struct{}{}
			}
			if personConditions[flags[i].Key] == nil {
				personConditions[flags[i].Key] = map[int]struct{}{}
			}
			personConditions[flags[i].Key][j] = struct{}{}
		}
	}
	return personConditions, nil
}

// validateVariants rejects the one shape known to panic during preprocessing.
func validateVariants(flag FeatureFlag) error {
	if flag.Filters.Multivariate == nil {
		return nil
	}
	for _, variant := range flag.Filters.Multivariate.Variants {
		if variant.RolloutPercentage == nil {
			return fmt.Errorf("flag %q has variant %q without a rollout percentage", flag.Key, variant.Key)
		}
	}
	return nil
}

// applyFlagDefinitions precomputes the evaluation lookups and atomically swaps in the
// new state.
func (poller *FeatureFlagsPoller) applyFlagDefinitions(data json.RawMessage, decoded flagDefinitions, etag string) {
	flags := decoded.Flags
	if flags == nil {
		// A successful API response without flags represents a loaded empty set.
		flags = []FeatureFlag{}
	}
	preDecodePayloads(flags, poller.Logger)

	groups := map[string]string{}
	if decoded.GroupTypeMapping != nil {
		groups = *decoded.GroupTypeMapping
	}

	flagsByKey := buildFlagsByKey(flags)
	state := &flagsState{
		featureFlags:            flags,
		flagsByKey:              flagsByKey,
		cohorts:                 preParseCohortValues(decoded.Cohorts),
		groups:                  groups,
		flagsEtag:               etag,
		minimalFlagCalledEvents: decoded.MinimalFlagCalledEvents,
		propertyMatchingVersion: decoded.PropertyMatchingVersion,
		projectLocation:         parseProjectTimezone(decoded.Timezone),
		definitions:             data,
		personConditions:        decoded.personConditions,
		untypedDependencies:     buildUntypedDependencyLookup(flagsByKey),
	}
	poller.state.Store(state)
	poller.definitionsLoaded.Store(true)
	poller.warnAboutUnresolvableFlags(state)
}

// warnAboutUnresolvableFlags logs the flags whose definition local evaluation never
// resolves. Each flag is warned about once until its definition changes, because the
// cache provider applies the same definitions again on every poll.
func (poller *FeatureFlagsPoller) warnAboutUnresolvableFlags(state *flagsState) {
	if poller.Logger == nil {
		return
	}
	poller.warnedUnresolvableMu.Lock()
	defer poller.warnedUnresolvableMu.Unlock()
	// Rebuilt from the current definitions, so a flag that is deleted or becomes
	// resolvable or client-only is forgotten and warns again if it later returns.
	warned := make(map[string]unresolvableFlagFingerprint)
	var experienceContinuityKeys, unsupportedDefinitionKeys []string
	for _, flag := range state.featureFlags {
		if flag.EvaluationRuntime != nil && *flag.EvaluationRuntime == "client" {
			continue
		}
		reason := definitionUnresolvedReason(flag, state, state.cohorts, false)
		if reason == "" {
			continue
		}
		fingerprint := unresolvableFlagFingerprint{reason: reason, definition: flagDefinitionHash(flag)}
		warned[flag.Key] = fingerprint
		if poller.warnedUnresolvableFlags[flag.Key] == fingerprint {
			continue
		}
		if reason == UnresolvedFlagReasonExperienceContinuity {
			experienceContinuityKeys = append(experienceContinuityKeys, flag.Key)
		} else {
			unsupportedDefinitionKeys = append(unsupportedDefinitionKeys, flag.Key)
		}
	}
	poller.warnedUnresolvableFlags = warned

	if len(experienceContinuityKeys) > 0 {
		poller.Logger.Warnf("[FEATURE FLAGS] You are using local evaluation but %d flag(s) have experience continuity enabled and cannot be resolved locally (reason: %s): %s. "+
			"Evaluating these flags makes a /flags request, or leaves them unresolved with OnlyEvaluateLocally. "+
			"To evaluate them locally, disable experience continuity on these flags in PostHog.",
			len(experienceContinuityKeys), UnresolvedFlagReasonExperienceContinuity, strings.Join(experienceContinuityKeys, ", "))
	}
	if len(unsupportedDefinitionKeys) > 0 {
		poller.Logger.Warnf("[FEATURE FLAGS] You are using local evaluation but %d flag(s) use something local evaluation does not support, such as a static cohort, an unknown operator, a malformed value, or a missing or circular flag dependency (reason: %s): %s. "+
			"Evaluating these flags makes a /flags request when evaluation reaches that part, or leaves them unresolved with OnlyEvaluateLocally. "+
			"To evaluate them locally, change these flags in PostHog or upgrade posthog-go.",
			len(unsupportedDefinitionKeys), UnresolvedFlagReasonUnsupportedDefinition, strings.Join(unsupportedDefinitionKeys, ", "))
	}
}

// flagDefinitionHash hashes the decoded flag. Struct fields encode in a fixed order and
// map keys sorted, so a cache provider that serializes the same definition differently
// does not repeat the warning.
func flagDefinitionHash(flag FeatureFlag) [sha1.Size]byte {
	// Payloads stay raw JSON with the key order of their source, so sort their keys too.
	if len(flag.Filters.Payloads) > 0 {
		payloads := make(map[string]json.RawMessage, len(flag.Filters.Payloads))
		for key, raw := range flag.Filters.Payloads {
			payloads[key] = canonicalJSON(raw)
		}
		flag.Filters.Payloads = payloads
	}
	encoded, _ := json.Marshal(flag)
	return sha1.Sum(encoded)
}

// canonicalJSON re-encodes raw JSON with sorted object keys. Numbers keep their text.
func canonicalJSON(raw json.RawMessage) json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return raw
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return canonical
}

// matchFeatureEnrollment returns an early-access feature flag's value from the person's
// enrollment: true or "true" is enrolled, and any other value that was passed, nil
// included, is opted out. Without the enrollment property the flag can't be resolved locally.
func matchFeatureEnrollment(flag FeatureFlag, personProperties Properties) (bool, error) {
	enrollmentKey := featureEnrollmentKey(flag)
	value, ok := personProperties[enrollmentKey]
	if !ok {
		return false, &InconclusiveMatchError{
			msg:    fmt.Sprintf("Flag has feature enrollment and '%s' was not passed", enrollmentKey),
			Reason: UnresolvedFlagReasonMissingContext,
		}
	}
	return isEnrolledValue(value), nil
}

func featureEnrollmentKey(flag FeatureFlag) string {
	return "$feature_enrollment/" + flag.Key
}

// enrollmentKnownAbsent reports that the caller lists the flag's enrollment key as a
// known-absent person property, which outranks a supplied value.
func (inputs *flagEvaluationInputs) enrollmentKnownAbsent(flag FeatureFlag) bool {
	_, listed := inputs.knownAbsent.personSet()[featureEnrollmentKey(flag)]
	return listed
}

// isEnrolledValue reports whether value is sent to /flags as JSON true or "true". Types with
// their own encoding are encoded, so they read here as they do there. A value that can't be
// encoded is opted out.
func isEnrolledValue(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	case *bool:
		return v != nil && *v
	case *string:
		return v != nil && *v == "true"
	case nil,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, json.Number,
		[]interface{}, map[string]interface{}, Properties:
		return false
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return false
	}
	encoded = bytes.TrimSpace(encoded)
	if len(encoded) == 0 || (encoded[0] != 't' && encoded[0] != '"') {
		return false
	}
	var decoded interface{}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return false
	}
	return decoded == true || decoded == "true"
}

// definitionUnresolvedReason returns the unresolved reason that comes from the flag's
// definition alone, so it is known when definitions load. It matches the reason local
// evaluation reports for the same cause.
func definitionUnresolvedReason(flag FeatureFlag, state *flagsState, cohorts map[string]PropertyGroup, ignoreFeatureEnrollment bool) UnresolvedFlagReason {
	// The flags service skips a flag with an untyped condition filter when it parses the
	// definitions, before it reads active, enrollment or the holdout.
	if flagHasConditionFilterWithoutType(flag) {
		return UnresolvedFlagReasonUnsupportedDefinition
	}
	flagsByKey, matchingVersion := state.flagsByKey, state.propertyMatchingVersion
	if !flag.Active {
		return ""
	}
	if flag.EnsureExperienceContinuity != nil && *flag.EnsureExperienceContinuity {
		return UnresolvedFlagReasonExperienceContinuity
	}
	// Enrollment decides the flag before its group aggregation and release conditions are
	// read, unless the call lists the enrollment key as known absent.
	if flag.Filters.FeatureEnrollment && !ignoreFeatureEnrollment {
		return ""
	}
	// A filter in any condition that cannot be checked locally whatever the call passes
	// makes the definition unsupported.
	visitedCohorts := map[string]struct{}{}
	for conditionIndex, condition := range flag.Filters.Groups {
		conditionAggregation := state.conditionAggregation(flag, conditionIndex)
		for _, property := range condition.Properties {
			if isIndexlessGroupFilterInPersonCondition(property, conditionAggregation) ||
				isUnsupportedProperty(property, flagsByKey, cohorts, matchingVersion, visitedCohorts) {
				return UnresolvedFlagReasonUnsupportedDefinition
			}
		}
	}
	return ""
}

func isUnsupportedProperty(property FlagProperty, flagsByKey map[string]FeatureFlag, cohorts map[string]PropertyGroup, matchingVersion int, visitedCohorts map[string]struct{}) bool {
	switch property.Type {
	case "flag":
		return flagDependencyDefinitionError(property, flagsByKey) != nil
	case "cohort":
		cohortID := valueToString(property.Value)
		cohort, ok := cohorts[cohortID]
		if !ok {
			return true
		}
		if _, visited := visitedCohorts[cohortID]; visited {
			return false
		}
		visitedCohorts[cohortID] = struct{}{}
		if len(cohort.ParsedValues) == 0 {
			cohort = preParsePG(cohort)
		}
		return isUnsupportedPropertyGroup(cohort, flagsByKey, cohorts, matchingVersion, visitedCohorts)
	default:
		return propertyFilterTypeError(property) != nil || filterDefinitionError(property, matchingVersion) != nil
	}
}

func isUnsupportedPropertyGroup(group PropertyGroup, flagsByKey map[string]FeatureFlag, cohorts map[string]PropertyGroup, matchingVersion int, visitedCohorts map[string]struct{}) bool {
	for i := range group.ParsedValues {
		value := &group.ParsedValues[i]
		if value.IsGroup {
			if isUnsupportedPropertyGroup(value.Group, flagsByKey, cohorts, matchingVersion, visitedCohorts) {
				return true
			}
		} else if isUnsupportedProperty(value.Property, flagsByKey, cohorts, matchingVersion, visitedCohorts) {
			return true
		}
	}
	return false
}

// publishFlagDefinitions stores definitions in the cache provider.
func (poller *FeatureFlagsPoller) publishFlagDefinitions(data json.RawMessage) {
	if poller.shuttingDown() {
		return
	}
	_, err := callCacheProvider(poller, poller.ctx, time.Time{}, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, poller.cacheProvider.OnFlagDefinitionsReceived(ctx, data)
	})
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider OnFlagDefinitionsReceived failed: %s", err)
	}
}

// shutdownCacheProvider releases the cache provider. If a provider call the
// poller already stopped waiting for is still running, Shutdown runs once that
// call returns instead, so the two never overlap, the provider still gets its
// cleanup, and shutdown doesn't wait for that call a second time. Shutdown gets
// its own cacheProviderTimeout; when it runs here, ctx's deadline also caps it,
// while a deferred Shutdown keeps ctx's values but not its deadline.
func (poller *FeatureFlagsPoller) shutdownCacheProvider(ctx context.Context) {
	if poller.cacheProvider == nil {
		return
	}

	// The wait for a running call uses its own deadline, not ctx, so after the
	// caller's deadline the polling goroutine still runs Shutdown once that call
	// returns.
	_, err := callCacheProviderAs(poller, ctx, time.Now().Add(poller.cacheProviderTimeout), true, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, poller.cacheProvider.Shutdown(ctx)
	})
	if errors.Is(err, errCacheProviderBusy) {
		poller.cacheProviderCalls.startShutdown()
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider Shutdown deferred: %s; it runs once that call returns", err)
		go poller.shutdownCacheProviderWhenIdle(ctx)
		return
	}
	if errors.Is(err, errCacheProviderClosed) {
		return
	}
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider Shutdown failed: %s", err)
	}
}

// shutdownCacheProviderWhenIdle runs the provider's Shutdown once the call that
// kept shutdownCacheProvider from running it returns, so connections or leases
// the provider releases there don't outlive the client. If that call never
// returns, Shutdown never runs.
func (poller *FeatureFlagsPoller) shutdownCacheProviderWhenIdle(ctx context.Context) {
	poller.cacheProviderCalls.waitIdle()
	// shutdownCacheProvider has already returned, so Shutdown gets its own
	// timeout but keeps ctx's values.
	ctx = context.WithoutCancel(ctx)
	// Waits again within its own limit, in case nothing else should claim the
	// provider between the call returning and this one starting.
	_, err := callCacheProviderAs(poller, ctx, time.Now().Add(poller.cacheProviderTimeout), true, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, poller.cacheProvider.Shutdown(ctx)
	})
	if errors.Is(err, errCacheProviderClosed) {
		return
	}
	if err != nil {
		poller.Logger.Errorf("[FEATURE FLAGS] Cache provider Shutdown failed: %s", err)
	}
}

const defaultCacheProviderTimeout = 10 * time.Second

var errCacheProviderBusy = errors.New("an earlier call to the cache provider has not returned")

// cacheProviderCalls admits one cache provider call at a time, including calls the
// poller stopped waiting for. The zero value is idle.
type cacheProviderCalls struct {
	mu sync.Mutex
	// active is closed when the running call returns; nil while idle.
	active chan struct{}
	// abandoned is set while the running call is one its caller stopped waiting for.
	abandoned bool
	// shutdownStarted is set once Shutdown has been called or deferred; no other
	// call starts after that.
	shutdownStarted bool
	// shutdownCalled is set once Shutdown has run, so it runs at most once.
	shutdownCalled bool
}

// acquire claims the provider. When a call is running it fails, or waits until
// waitUntil for that call to return. A zero waitUntil means no wait, and a call
// its caller already stopped waiting for is not waited for again.
func (calls *cacheProviderCalls) acquire(waitUntil time.Time) bool {
	var timeout <-chan time.Time
	for {
		calls.mu.Lock()
		active := calls.active
		if active != nil && calls.abandoned {
			calls.mu.Unlock()
			return false
		}
		if active == nil {
			if !waitUntil.IsZero() && !time.Now().Before(waitUntil) {
				calls.mu.Unlock()
				return false
			}
			calls.active = make(chan struct{})
			calls.mu.Unlock()
			return true
		}
		calls.mu.Unlock()

		if waitUntil.IsZero() {
			return false
		}
		if timeout == nil {
			timer := time.NewTimer(time.Until(waitUntil))
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case <-active:
		case <-timeout:
			return false
		}
	}
}

// admit reports whether a call that holds the provider may run: none other may
// once Shutdown has started, and Shutdown runs at most once.
func (calls *cacheProviderCalls) admit(isShutdown bool) bool {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	if !isShutdown {
		return !calls.shutdownStarted
	}
	if calls.shutdownCalled {
		return false
	}
	calls.shutdownStarted = true
	calls.shutdownCalled = true
	return true
}

// startShutdown stops any call other than Shutdown from starting.
func (calls *cacheProviderCalls) startShutdown() {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.shutdownStarted = true
}

// waitIdle blocks until no call is running.
func (calls *cacheProviderCalls) waitIdle() {
	for {
		calls.mu.Lock()
		active := calls.active
		calls.mu.Unlock()
		if active == nil {
			return
		}
		<-active
	}
}

// running returns the channel of the call the caller holds; only the holder
// may call it.
func (calls *cacheProviderCalls) running() chan struct{} {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	return calls.active
}

// abandon records that its caller stopped waiting for the call identified by
// active. It does nothing once that call has returned.
func (calls *cacheProviderCalls) abandon(active chan struct{}) {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	if calls.active == active {
		calls.abandoned = true
	}
}

func (calls *cacheProviderCalls) release() {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	close(calls.active)
	calls.active = nil
	calls.abandoned = false
}

type cacheProviderResult[T any] struct {
	value T
	err   error
}

// callCacheProvider runs call in its own goroutine with a context bounded by
// cacheProviderTimeout, and stops waiting once that context is done, so a provider
// that ignores ctx cannot stall the poller. A panic in call becomes an error.
// Until an abandoned call returns, later calls fail with errCacheProviderBusy,
// immediately or, with a non-zero waitUntil, once waitUntil passes.
func callCacheProvider[T any](poller *FeatureFlagsPoller, parent context.Context, waitUntil time.Time, call func(context.Context) (T, error)) (T, error) {
	return callCacheProviderAs(poller, parent, waitUntil, false, call)
}

var errCacheProviderClosed = errors.New("the cache provider has been shut down")

// callCacheProviderAs is callCacheProvider for Shutdown when isShutdown is true:
// it marks the provider closed, so no other call starts afterwards.
func callCacheProviderAs[T any](poller *FeatureFlagsPoller, parent context.Context, waitUntil time.Time, isShutdown bool, call func(context.Context) (T, error)) (T, error) {
	var zero T
	if !poller.cacheProviderCalls.acquire(waitUntil) {
		return zero, errCacheProviderBusy
	}
	if !poller.cacheProviderCalls.admit(isShutdown) {
		poller.cacheProviderCalls.release()
		return zero, errCacheProviderClosed
	}
	active := poller.cacheProviderCalls.running()

	if isShutdown && parent.Err() != nil {
		// The caller stopped waiting, so cleanup runs in the background under
		// its own bound instead of failing on an expired context.
		parent = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithTimeout(parent, poller.cacheProviderTimeout)
	defer cancel()

	results := make(chan cacheProviderResult[T], 1)
	go func() {
		var result cacheProviderResult[T]
		defer func() {
			if recovered := recover(); recovered != nil {
				result = cacheProviderResult[T]{err: fmt.Errorf("panic (%T)", recovered)}
			}
			poller.cacheProviderCalls.release()
			results <- result
		}()
		result.value, result.err = call(ctx)
		if deadline, _ := ctx.Deadline(); result.err == nil && !time.Now().Before(deadline) {
			// A result produced after the deadline must not override the timeout fallback.
			result = cacheProviderResult[T]{err: context.DeadlineExceeded}
		}
	}()

	select {
	case result := <-results:
		return result.value, result.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The call used up its own timeout, so shutdown doesn't wait for it again.
			poller.cacheProviderCalls.abandon(active)
		}
		return zero, ctx.Err()
	}
}

// fetchFlagDefinitions fetches the latest feature flag definitions from the PostHog API.
// When publish is true, a successful response is also stored in the cache provider.
func (poller *FeatureFlagsPoller) fetchFlagDefinitions(publish bool) error {
	if poller.shuttingDown() {
		return ErrClosed
	}

	credential, err := poller.flagDefinitionsCredential()
	if err != nil {
		return err
	}
	if poller.shuttingDown() {
		return ErrClosed
	}

	// Read current ETag from state (lock-free)
	currentState := poller.state.Load()
	currentEtag := ""
	if currentState != nil {
		currentEtag = currentState.flagsEtag
	}

	res, cancel, err := poller.localEvaluationFlags(bearerHeader(credential), currentEtag)
	if err == nil && res.StatusCode == http.StatusUnauthorized && poller.workloadTokens != nil && poller.workloadTokens.retryAfterUnauthorized(credential) {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxWorkloadResponseBytes))
		res.Body.Close()
		cancel()
		if poller.shuttingDown() {
			return ErrClosed
		}
		if credential, err = poller.flagDefinitionsCredential(); err != nil {
			return err
		}
		if poller.shuttingDown() {
			return ErrClosed
		}
		res, cancel, err = poller.localEvaluationFlags(bearerHeader(credential), currentEtag)
	}
	if err != nil {
		if poller.shuttingDown() {
			return ErrClosed
		}
		poller.Logger.Errorf("Unable to fetch feature flags: %s", err)
		return fmt.Errorf("fetch feature flag definitions: %w", err)
	}
	defer cancel()
	defer res.Body.Close()

	// Handle 304 Not Modified - flags haven't changed, skip processing
	if res.StatusCode == http.StatusNotModified {
		poller.Logger.Debugf("[FEATURE FLAGS] Flags not modified (304), using cached data")
		// Update ETag if server returned one (preserve existing if not)
		if newEtag := res.Header.Get("ETag"); newEtag != "" && currentState != nil {
			// Atomically swap with updated ETag
			newState := *currentState
			newState.flagsEtag = newEtag
			poller.state.Store(&newState)
		}
		// Republished so that a cache entry with a TTL does not expire while the
		// definitions keep coming back unchanged.
		if publish && currentState != nil {
			poller.publishFlagDefinitions(currentState.definitions)
		}
		if currentState == nil {
			return errNoCachedFlagDefinitions
		}
		return nil
	}

	// Handle quota limit response (HTTP 402)
	if res.StatusCode == http.StatusPaymentRequired {
		// Clear existing flags when quota limited - atomic swap
		cleared := &flagsState{
			featureFlags: []FeatureFlag{},
			cohorts:      map[string]PropertyGroup{},
			groups:       map[string]string{},
			flagsEtag:    "",
		}
		poller.state.Store(cleared)
		poller.warnAboutUnresolvableFlags(cleared)
		poller.Logger.Warnf("[FEATURE FLAGS] PostHog feature flags quota limited, resetting feature flag data. Learn more about billing limits at https://posthog.com/docs/billing/limits-alerts")
		return ErrFlagDefinitionsQuotaLimited
	}

	if res.StatusCode != http.StatusOK {
		poller.Logger.Errorf("Unable to fetch feature flags, status: %s", res.Status)
		return fmt.Errorf("fetch feature flag definitions: status %s", res.Status)
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		poller.Logger.Errorf("Unable to fetch feature flags: %s", err)
		return fmt.Errorf("read feature flag definitions: %w", err)
	}
	decoded, err := decodeFlagDefinitions(resBody)
	if err != nil {
		poller.Logger.Errorf("Unable to unmarshal response from api/feature_flag/local_evaluation: %s", err)
		return fmt.Errorf("decode feature flag definitions: %w", err)
	}

	// Store new ETag from response (clear if server stops sending)
	poller.applyFlagDefinitions(resBody, decoded, res.Header.Get("ETag"))

	if publish {
		poller.publishFlagDefinitions(resBody)
	}
	return nil
}

// canFetchDefinitions reports whether the poller has a credential for the
// definitions endpoint.
func (poller *FeatureFlagsPoller) canFetchDefinitions() bool {
	return poller.personalApiKey != "" || poller.workloadTokens != nil
}

// flagDefinitionsCredential returns the bearer credential for the definitions
// request: a workload token when workload identity is configured, otherwise
// the secret key.
func (poller *FeatureFlagsPoller) flagDefinitionsCredential() (string, error) {
	if poller.workloadTokens != nil {
		token, err := poller.workloadTokens.accessToken(poller.ctx)
		if err != nil {
			if poller.shuttingDown() {
				return "", ErrClosed
			}
			return "", fmt.Errorf("fetch feature flag definitions: %w", err)
		}
		return token, nil
	}
	if poller.personalApiKey == "" {
		poller.Logger.Warnf("PostHog secret key is not configured; fetching feature flag definitions requires a SecretKey.")
		return "", ErrNoSecretKey
	}
	return poller.personalApiKey, nil
}

func bearerHeader(credential string) http.Header {
	return http.Header{"Authorization": []string{"Bearer " + credential}}
}

// getMinimalFlagCalledEvents reports whether the local-evaluation payload
// enabled minimal $feature_flag_called events. False until definitions have
// been loaded, so missing state always yields full events.
func (poller *FeatureFlagsPoller) getMinimalFlagCalledEvents() bool {
	state := poller.state.Load()
	return state != nil && state.minimalFlagCalledEvents
}

// GetFeatureFlag evaluates one flag using locally loaded definitions when possible.
// It returns the flag value, whether that value was locally evaluated, and an error.
// If local evaluation is inconclusive and OnlyEvaluateLocally is false, it falls back to /flags.
func (poller *FeatureFlagsPoller) GetFeatureFlag(flagConfig FeatureFlagPayload) (interface{}, bool, error) {
	if err := validateKnownAbsentPropertyKeys(flagConfig.PersonPropertyKeysKnownAbsent, flagConfig.GroupPropertyKeysKnownAbsent); err != nil {
		return nil, false, err
	}
	flag, state, err := poller.getFeatureFlagWithState(flagConfig)
	knownAbsent := flagConfig.knownAbsentPropertyKeys()

	var result interface{}
	locallyEvaluated := false

	if flag.Key != "" {
		result, err = poller.computeFlagLocally(
			flag,
			flagConfig.DistinctId,
			flagConfig.DeviceId,
			flagConfig.Groups,
			flagConfig.PersonProperties,
			flagConfig.GroupProperties,
			knownAbsent,
			state.cohorts,
			state,
		)
		locallyEvaluated = err == nil && result != nil
	}

	if err != nil {
		poller.Logger.Warnf("Unable to compute flag locally (%s) - %s", flagConfig.Key, err)
		result = nil
	}

	if (err != nil || result == nil) && !flagConfig.OnlyEvaluateLocally {
		result, err = poller.getFeatureFlagVariant(flagConfig.Key, flagConfig.DistinctId, flagConfig.DeviceId, flagConfig.Groups, flagConfig.PersonProperties, flagConfig.GroupProperties, knownAbsent)
		if err != nil {
			return nil, locallyEvaluated, err
		}
	}

	return result, locallyEvaluated, err
}

// GetFeatureFlagPayload returns the payload for the evaluated flag value.
// It tries local payloads first and falls back to the remote API unless OnlyEvaluateLocally is true.
func (poller *FeatureFlagsPoller) GetFeatureFlagPayload(flagConfig FeatureFlagPayload) (string, error) {
	if err := validateKnownAbsentPropertyKeys(flagConfig.PersonPropertyKeysKnownAbsent, flagConfig.GroupPropertyKeysKnownAbsent); err != nil {
		return "", err
	}
	flag, state, err := poller.getFeatureFlagWithState(flagConfig)
	knownAbsent := flagConfig.knownAbsentPropertyKeys()

	var variant interface{}

	if flag.Key != "" {
		variant, err = poller.computeFlagLocally(
			flag,
			flagConfig.DistinctId,
			flagConfig.DeviceId,
			flagConfig.Groups,
			flagConfig.PersonProperties,
			flagConfig.GroupProperties,
			knownAbsent,
			state.cohorts,
			state,
		)
	}
	if err != nil {
		poller.Logger.Warnf("Unable to compute flag locally (%s) - %s", flagConfig.Key, err)
	} else if variant != nil {
		if decoded, ok := flag.Filters.DecodedPayloads[variantToString(variant)]; ok {
			return decoded, nil
		}
	}

	if (variant == nil || err != nil) && !flagConfig.OnlyEvaluateLocally {
		result, err := poller.getFeatureFlagPayload(flagConfig.Key, flagConfig.DistinctId, flagConfig.DeviceId, flagConfig.Groups, flagConfig.PersonProperties, flagConfig.GroupProperties, knownAbsent)
		if err != nil {
			return "", err
		}

		return result, nil
	}

	return "", errors.New("unable to compute flag locally")
}

// flagValueAndPayload holds the result of a single flag evaluation that returns
// both the flag value and its payload, avoiding the need for double evaluation.
type flagValueAndPayload struct {
	value            interface{}
	payload          string
	err              error
	locallyEvaluated bool
	hasExperiment    *bool
	// minimalFlagCalledEvents carries the minimal $feature_flag_called gate
	// from whichever source produced the value (local definitions or the
	// remote /flags response).
	minimalFlagCalledEvents bool
	// flagFailed is set when /flags included the key but could not evaluate it.
	// The enabled value on that detail is not a decision.
	flagFailed                bool
	errorsWhileComputingFlags bool
}

// GetFeatureFlagWithPayload evaluates a feature flag once and returns both its value
// and payload. This avoids the double evaluation that would happen when calling
// GetFeatureFlag and GetFeatureFlagPayload separately.
func (poller *FeatureFlagsPoller) GetFeatureFlagWithPayload(flagConfig FeatureFlagPayload) flagValueAndPayload {
	if err := validateKnownAbsentPropertyKeys(flagConfig.PersonPropertyKeysKnownAbsent, flagConfig.GroupPropertyKeysKnownAbsent); err != nil {
		return flagValueAndPayload{err: err}
	}
	flag, state, err := poller.getFeatureFlagWithState(flagConfig)
	knownAbsent := flagConfig.knownAbsentPropertyKeys()

	var result interface{}

	if flag.Key != "" {
		result, err = poller.computeFlagLocally(
			flag,
			flagConfig.DistinctId,
			flagConfig.DeviceId,
			flagConfig.Groups,
			flagConfig.PersonProperties,
			flagConfig.GroupProperties,
			knownAbsent,
			state.cohorts,
			state,
		)
	}

	if err != nil {
		poller.Logger.Warnf("Unable to compute flag locally (%s) - %s", flagConfig.Key, err)
		// An inconclusive match can come back with false, which is not an evaluated value.
		result = nil
	}

	// Try to resolve payload from local evaluation result using pre-decoded payloads
	var payload string
	if err == nil && result != nil {
		variantKey := variantToString(result)
		if decoded, ok := flag.Filters.DecodedPayloads[variantKey]; ok {
			payload = decoded
		}
	}

	locallyEvaluated := err == nil && result != nil
	flagFailed := false
	errorsWhileComputingFlags := false
	hasExperiment := flag.HasExperiment
	minimalFlagCalledEvents := state != nil && state.minimalFlagCalledEvents

	// Fall back to remote evaluation if local didn't produce a result
	if (err != nil || result == nil) && !flagConfig.OnlyEvaluateLocally {
		flagsResponse, remoteErr := poller.getFeatureFlagVariants(flagConfig.DistinctId, flagConfig.DeviceId, flagConfig.Groups, flagConfig.PersonProperties, flagConfig.GroupProperties, knownAbsent)
		if remoteErr != nil {
			return flagValueAndPayload{value: nil, err: remoteErr}
		}
		locallyEvaluated = false
		// Clear local eval error — we successfully made a remote request
		err = nil
		// The remote response is now the source of the flag value, so it is
		// also the source of has_experiment and of the minimal-event gate:
		// reset both and only pick them up from the response.
		hasExperiment = nil
		minimalFlagCalledEvents = false
		if flagsResponse != nil {
			errorsWhileComputingFlags = flagsResponse.ErrorsWhileComputingFlags
			minimalFlagCalledEvents = flagsResponse.MinimalFlagCalledEvents
			if remoteFlagFailed(flagsResponse, flagConfig.Key) {
				// enabled=false on a failed detail is a placeholder. Leave the
				// value unset so the caller reports evaluation_failed.
				result = nil
				flagFailed = true
			} else if flagValue, ok := flagsResponse.FeatureFlags[flagConfig.Key]; ok {
				result = flagValue
				if rawPayload, ok := flagsResponse.FeatureFlagPayloads[flagConfig.Key]; ok {
					decoded, payloadErr := decodePayload(rawPayload)
					if payloadErr != nil && poller.Logger != nil {
						poller.Logger.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s - %s", flagConfig.Key, payloadErr)
					}
					payload = decoded
				}
				if detail, ok := flagsResponse.Flags[flagConfig.Key]; ok {
					hasExperiment = detail.Metadata.HasExperiment
					flagFailed = flagDetailUnreadable(detail)
				}
			} else {
				// Flag not in remote response — treat as false (matches getFeatureFlagVariant behavior)
				result = false
			}
		} else {
			result = false
		}
	}

	return flagValueAndPayload{value: result, payload: payload, err: err, locallyEvaluated: locallyEvaluated, hasExperiment: hasExperiment, minimalFlagCalledEvents: minimalFlagCalledEvents, flagFailed: flagFailed, errorsWhileComputingFlags: errorsWhileComputingFlags}
}

func (poller *FeatureFlagsPoller) getFeatureFlag(flagConfig FeatureFlagPayload) (FeatureFlag, error) {
	flag, _, err := poller.getFeatureFlagWithState(flagConfig)
	return flag, err
}

// Select the flag and its matching context from one immutable definitions snapshot.
func (poller *FeatureFlagsPoller) getFeatureFlagWithState(flagConfig FeatureFlagPayload) (FeatureFlag, *flagsState, error) {
	<-poller.firstFeatureFlagRequestFinished
	poller.retryFailedLoad()
	state := poller.state.Load()
	if state == nil || state.flagsByKey == nil {
		return FeatureFlag{}, state, errors.New("flags were not successfully fetched yet")
	}
	return state.flagsByKey[flagConfig.Key], state, nil
}

// GetAllFlags evaluates every available flag for the configured user.
// Values are bools for boolean flags or strings for multivariate variants.
func (poller *FeatureFlagsPoller) GetAllFlags(flagConfig FeatureFlagPayloadNoKey) (map[string]interface{}, error) {
	if err := validateKnownAbsentPropertyKeys(flagConfig.PersonPropertyKeysKnownAbsent, flagConfig.GroupPropertyKeysKnownAbsent); err != nil {
		return nil, err
	}
	state, err := poller.getLoadedState()
	if err != nil {
		if flagConfig.OnlyEvaluateLocally {
			return nil, err
		}
		// No definitions loaded: evaluate nothing locally and fall back to /flags.
		state = &flagsState{}
	}
	featureFlags := state.featureFlags
	fallbackToDecide := false
	cohorts := state.cohorts
	knownAbsent := flagConfig.knownAbsentPropertyKeys()

	// Pre-size response map to avoid rehashing as flags are added
	response := make(map[string]interface{}, len(featureFlags))

	if len(featureFlags) == 0 {
		fallbackToDecide = true
	} else {
		for _, storedFlag := range featureFlags {
			result, err := poller.computeFlagLocally(
				storedFlag,
				flagConfig.DistinctId,
				flagConfig.DeviceId,
				flagConfig.Groups,
				flagConfig.PersonProperties,
				flagConfig.GroupProperties,
				knownAbsent,
				cohorts,
				state,
			)
			if err != nil {
				poller.Logger.Warnf("Unable to compute flag locally (%s) - %s", storedFlag.Key, err)
				fallbackToDecide = true
			} else {
				response[storedFlag.Key] = result
			}
		}
	}

	if fallbackToDecide && !flagConfig.OnlyEvaluateLocally {
		flagsResponse, err := poller.getFeatureFlagVariants(
			flagConfig.DistinctId,
			flagConfig.DeviceId,
			flagConfig.Groups,
			flagConfig.PersonProperties,
			flagConfig.GroupProperties,
			knownAbsent,
		)

		if err != nil {
			return response, err
		}
		if !isFeatureFlagsQuotaLimited(flagsResponse, poller.Logger) {
			copyEvaluatedFlagValues(response, flagsResponse)
		}
	}

	return response, nil
}

// flagEvaluationInputs are the inputs of a top-level flag evaluation. A flag dependency
// is evaluated from the same inputs, as if it were evaluated directly.
type flagEvaluationInputs struct {
	distinctId       string
	deviceId         *string
	groups           Groups
	personProperties Properties
	groupProperties  map[string]Properties
	knownAbsent      *knownAbsentPropertyKeys
	cohorts          map[string]PropertyGroup
	// personPropertiesWithID caches personPropertiesWithDistinctId, which copies the
	// person properties when they lack distinct_id. Evaluation only reads it.
	personPropertiesWithID Properties
	// dependencyDepth counts the nested flag dependency evaluations in progress, so
	// recursion stops at maxFlagDependencyDepth.
	dependencyDepth int
	// dependencyDepthLimitReached reports that recursion stopped at the guard, which
	// makes the whole evaluation inconclusive unless it requires the server.
	dependencyDepthLimitReached bool
}

// maxFlagDependencyDepth is a recursion guard for nested flag dependency evaluation,
// not a limit on the depth of the dependency graph. Server chains list every
// prerequisite first, so their evaluation stays shallow. Recursion past the guard,
// such as through a cycle the chains don't report, makes the evaluation inconclusive.
const maxFlagDependencyDepth = 100

// groupKey returns the key supplied for a group type. An empty key counts as no
// group key, as the flags service treats it.
func (inputs *flagEvaluationInputs) groupKey(groupType string) (string, bool) {
	key := inputs.groups[groupType]
	return key, key != ""
}

var errDependencyDepthLimit = &InconclusiveMatchError{
	msg:    fmt.Sprintf("Flag dependency evaluation is nested deeper than the limit of %d", maxFlagDependencyDepth),
	Reason: UnresolvedFlagReasonUnresolvedDependency,
}

func (poller *FeatureFlagsPoller) computeFlagLocally(
	flag FeatureFlag,
	distinctId string,
	deviceId *string,
	groups Groups,
	personProperties Properties,
	groupProperties map[string]Properties,
	knownAbsent *knownAbsentPropertyKeys,
	cohorts map[string]PropertyGroup,
	snapshots ...*flagsState,
) (interface{}, error) {
	state := poller.evaluationState(snapshots)
	// evaluationCache is created lazily — only allocated when flag has dependencies.
	// For simple flags (no dependencies), this avoids a map allocation per evaluation.
	var evaluationCache map[string]interface{}
	if flagHasDependencies(flag) {
		evaluationCache = make(map[string]interface{})
	}
	inputs := flagEvaluationInputs{
		distinctId:       distinctId,
		deviceId:         deviceId,
		groups:           groups,
		personProperties: personProperties,
		groupProperties:  groupProperties,
		knownAbsent:      knownAbsent,
		cohorts:          cohorts,
	}
	result, err := poller.computeFlagFromInputs(flag, &inputs, evaluationCache, state)
	if inputs.dependencyDepthLimitReached && !isServerEvalError(err) {
		return nil, errDependencyDepthLimit
	}
	return result, err
}

// computeFlagFromInputs evaluates flag with its own aggregation. A dependency shares
// evaluationCache with the flag that references it. Without a usable key for the flag's
// group type, its conditions on that group are skipped, as the flags service skips them.
func (poller *FeatureFlagsPoller) computeFlagFromInputs(
	flag FeatureFlag,
	inputs *flagEvaluationInputs,
	evaluationCache map[string]interface{},
	state *flagsState,
) (interface{}, error) {
	if flagHasConditionFilterWithoutType(flag) {
		return nil, errConditionFilterWithoutType
	}

	if !flag.Active {
		return false, nil
	}

	if flag.EnsureExperienceContinuity != nil && *flag.EnsureExperienceContinuity {
		return nil, &InconclusiveMatchError{msg: "Flag has experience continuity enabled", Reason: UnresolvedFlagReasonExperienceContinuity}
	}

	// A dependency on a flag with an untyped condition filter makes the whole flag
	// unresolved, not just the condition that contains the dependency. Inactive flags
	// resolve as false and experience continuity ranks above unresolved dependencies.
	var depFlagKey string
	var hasUntypedDependency bool
	if state.untypedDependencies != nil {
		depFlagKey, hasUntypedDependency = state.untypedDependencies[flag.Key]
	} else {
		depFlagKey, hasUntypedDependency = flagUntypedDependency(flag, state.flagsByKey)
	}
	if hasUntypedDependency {
		reason := pickUnresolvedReason(
			definitionUnresolvedReason(flag, state, inputs.cohorts, inputs.enrollmentKnownAbsent(flag)),
			UnresolvedFlagReasonUnresolvedDependency,
		)
		err := untypedDependencyError(depFlagKey)
		err.Reason = reason
		return nil, err
	}

	// Enrollment is a person property, so it is read from the person properties on
	// group-aggregated flags too, before the group key is required. A listed enrollment
	// key is absent, so the person isn't enrolled and ordinary targeting decides the flag.
	if flag.Filters.FeatureEnrollment && !inputs.enrollmentKnownAbsent(flag) {
		enrolled, err := matchFeatureEnrollment(flag, inputs.personProperties)
		if err != nil {
			return nil, err
		}
		return enrolled, nil
	}

	// Use pre-built flagsByKey index (built once when flags are fetched, not per evaluation)
	flagsByKey := state.flagsByKey

	if flag.Filters.AggregationGroupTypeIndex != nil {
		groupType, exists := state.groups[fmt.Sprintf("%d", *flag.Filters.AggregationGroupTypeIndex)]

		if !exists {
			errMessage := "flag has unknown group type index"
			return nil, errors.New(errMessage)
		}

		groupKey, exists := inputs.groupKey(groupType)

		if !exists {
			return poller.matchFeatureFlagProperties(flag, "", nil, nil, nil, flagsByKey, evaluationCache, inputs, state)
		}

		focusedGroupProperties := inputs.groupProperties[groupType]
		if _, ok := focusedGroupProperties["$group_key"]; !ok {
			focusedGroupProperties = Properties{"$group_key": groupKey}.Merge(focusedGroupProperties)
		}
		return poller.matchFeatureFlagProperties(flag, groupKey, nil, focusedGroupProperties, inputs.knownAbsent.groupSet(groupType), flagsByKey, evaluationCache, inputs, state)
	} else {
		// Only add distinct_id if the flag has conditions that check person properties.
		// For simple flags (no property conditions), this avoids creating a map that's never read.
		localPersonProperties := inputs.personProperties
		if flagHasPersonProperties(flag) {
			localPersonProperties = inputs.personPropertiesWithDistinctId()
		}
		return poller.matchFeatureFlagProperties(flag, inputs.distinctId, inputs.deviceId, localPersonProperties, inputs.knownAbsent.personSet(), flagsByKey, evaluationCache, inputs, state)
	}
}

// personPropertiesWithDistinctId returns the person properties with distinct_id added
// when the caller didn't pass it.
func (inputs *flagEvaluationInputs) personPropertiesWithDistinctId() Properties {
	if inputs.personPropertiesWithID != nil {
		return inputs.personPropertiesWithID
	}
	personProperties := inputs.personProperties
	if _, ok := personProperties["distinct_id"]; ok {
		return personProperties
	}
	localPersonProperties := make(Properties, len(personProperties)+1)
	localPersonProperties["distinct_id"] = inputs.distinctId
	for k, v := range personProperties {
		localPersonProperties[k] = v
	}
	inputs.personPropertiesWithID = localPersonProperties
	return localPersonProperties
}

// flagGroupKeyIsMissing reports a flag aggregated by a mapped group type that has no
// usable key.
func (inputs *flagEvaluationInputs) flagGroupKeyIsMissing(flag FeatureFlag, state *flagsState) bool {
	if flag.Filters.AggregationGroupTypeIndex == nil {
		return false
	}
	groupType, exists := state.groups[fmt.Sprintf("%d", *flag.Filters.AggregationGroupTypeIndex)]
	if !exists {
		return false
	}
	_, hasGroup := inputs.groupKey(groupType)
	return !hasGroup
}

func getMatchingVariant(flag FeatureFlag, bucketingId string) interface{} {
	// Use pre-computed lookup table if available, otherwise compute on the fly
	lookupTable := flag.Filters.VariantLookupTable
	if lookupTable == nil {
		// Fast path: no multivariate variants means boolean flag — skip hash computation
		if flag.Filters.Multivariate == nil || len(flag.Filters.Multivariate.Variants) == 0 {
			return true
		}
		lookupTable = getVariantLookupTable(flag)
	}
	if len(lookupTable) == 0 {
		return true
	}

	hashValue := calculateHash(flag.Key, bucketingId, "variant")
	for _, variant := range lookupTable {
		if hashValue >= float64(variant.ValueMin) && hashValue < float64(variant.ValueMax) {
			return variant.Key
		}
	}

	return true
}

func isDeviceBucketed(flag FeatureFlag) bool {
	return flag.BucketingIdentifier != nil && *flag.BucketingIdentifier == bucketingIdentifierDevice
}

func getBucketingID(flag FeatureFlag, distinctId string, deviceId *string) string {
	if isDeviceBucketed(flag) && deviceId != nil && *deviceId != "" {
		return *deviceId
	}
	return distinctId
}

func isMissingDeviceID(flag FeatureFlag, deviceId *string) bool {
	return isDeviceBucketed(flag) && (deviceId == nil || *deviceId == "")
}

// conditionNeedsBucketingHash mirrors condition_needs_bucketing_hash in
// rust/feature-flags/src/flags/flag_operations.rs: a single reachable variant
// still needs the hash, since hashes past its share map to no variant.
func conditionNeedsBucketingHash(flag FeatureFlag, condition FeatureFlagCondition) bool {
	if condition.RolloutPercentage != nil && *condition.RolloutPercentage < 100 {
		return true
	}
	multivariate := flag.Filters.Multivariate
	if multivariate == nil {
		return false
	}
	if condition.Variant != nil && containsVariant(multivariate.Variants, *condition.Variant) {
		return false
	}
	for _, variant := range multivariate.Variants {
		if variant.RolloutPercentage != nil && *variant.RolloutPercentage > 0 {
			return *variant.RolloutPercentage < 100
		}
	}
	return false
}

func getVariantLookupTable(flag FeatureFlag) []FlagVariantMeta {
	multivariates := flag.Filters.Multivariate
	if multivariates == nil || multivariates.Variants == nil {
		return nil
	}

	lookupTable := make([]FlagVariantMeta, 0, len(multivariates.Variants))
	valueMin := 0.00
	for _, variant := range multivariates.Variants {
		valueMax := valueMin + *variant.RolloutPercentage/100.
		lookupTable = append(lookupTable, FlagVariantMeta{ValueMin: valueMin, ValueMax: valueMax, Key: variant.Key})
		valueMin = valueMax
	}
	return lookupTable
}

func (poller *FeatureFlagsPoller) matchFeatureFlagProperties(
	flag FeatureFlag,
	distinctId string,
	deviceId *string,
	properties Properties,
	propertiesKnownAbsent propertyKeySet,
	flagsByKey map[string]FeatureFlag,
	evaluationCache map[string]interface{},
	inputs *flagEvaluationInputs,
	state *flagsState,
) (interface{}, error) {
	cohorts := inputs.cohorts
	conditions := flag.Filters.Groups
	// Holdouts precede release conditions: a held-out identifier is excluded from
	// the flag's targeting entirely rather than bucketed into one of its variants.
	// Per-condition aggregation below never changes holdout membership.
	flagGroupKeyIsMissing := inputs.flagGroupKeyIsMissing(flag, state)
	if flagGroupKeyIsMissing && holdoutExcludesAnyone(flag) {
		// The flags service would hash an empty group key, so the holdout can't be decided locally.
		reason := pickUnresolvedReason(definitionUnresolvedReason(flag, state, cohorts, true), UnresolvedFlagReasonMissingContext)
		return nil, errHoldoutMissingGroupKey.withReason(reason)
	}
	holdoutVariant, held, err := getHoldoutVariant(flag, distinctId, deviceId)
	if err != nil {
		// No condition can be checked without the bucketing value, so a cause in the
		// definition outranks the missing device id.
		reason := pickUnresolvedReason(definitionUnresolvedReason(flag, state, cohorts, true), UnresolvedFlagReasonMissingContext)
		return nil, errHoldoutMissingDeviceID.withReason(reason)
	}
	if held {
		return holdoutVariant, nil
	}
	bucketingId := getBucketingID(flag, distinctId, deviceId)
	missingDeviceID := isMissingDeviceID(flag, inputs.deviceId)

	flagAggregation := flag.Filters.AggregationGroupTypeIndex
	groupTypeMapping := state.groups
	var inconclusiveReason UnresolvedFlagReason

	for conditionIndex, condition := range conditions {
		conditionAggregation := state.conditionAggregation(flag, conditionIndex)

		effectiveProperties := properties
		effectiveKnownAbsent := propertiesKnownAbsent
		effectiveBucketingId := bucketingId

		if uint8PtrEqual(conditionAggregation, flagAggregation) {
			// A condition on the flag's group type without a usable key can't match.
			if flagGroupKeyIsMissing {
				continue
			}
		} else {
			// Mixed targeting: the condition's aggregation differs from the flag's.
			if conditionAggregation == nil {
				effectiveProperties = inputs.personProperties
				if len(condition.Properties) > 0 {
					effectiveProperties = inputs.personPropertiesWithDistinctId()
				}
				effectiveKnownAbsent = inputs.knownAbsent.personSet()
				effectiveBucketingId = getBucketingID(flag, inputs.distinctId, inputs.deviceId)
			} else {
				groupType, exists := groupTypeMapping[fmt.Sprintf("%d", *conditionAggregation)]
				if !exists {
					continue
				}
				groupKey, hasGroup := inputs.groupKey(groupType)
				if !hasGroup {
					continue
				}
				focusedGroupProperties := inputs.groupProperties[groupType]
				focusedKnownAbsent := inputs.knownAbsent.groupSet(groupType)
				if _, exists := focusedGroupProperties["$group_key"]; !exists {
					focusedGroupProperties = Properties{"$group_key": groupKey}.Merge(focusedGroupProperties)
				}
				effectiveProperties = focusedGroupProperties
				effectiveKnownAbsent = focusedKnownAbsent
				effectiveBucketingId = groupKey
			}
		}

		matchResult, err := poller.isConditionMatch(flag, effectiveBucketingId, condition, conditionAggregation, effectiveProperties, effectiveKnownAbsent, cohorts, flagsByKey, evaluationCache, inputs, state)
		if err != nil {
			// Use direct type switch instead of errors.As to avoid pointer escape allocations.
			// Our error types are returned directly (not wrapped), so type assertion suffices.
			switch e := err.(type) {
			case *RequiresServerEvaluationError:
				// Static cohort or other missing server-side data - must fallback to API.
				// Evaluation stops here, and filters it skipped in any condition or cohort
				// can still carry a higher reason.
				reason := inconclusiveReason
				if definitionReason := definitionUnresolvedReason(flag, state, cohorts, true); definitionReason != "" {
					reason = pickUnresolvedReason(reason, definitionReason)
				}
				return nil, e.withReason(reason)
			case *InconclusiveMatchError:
				// Evaluation error (invalid date, missing property, etc.)
				// Track that we had an inconclusive match, but try other conditions
				inconclusiveReason = pickUnresolvedReason(inconclusiveReason, e.Reason)
			default:
				return nil, err
			}
		}

		// Without the device id, a person condition whose outcome depends on the hash
		// can't be bucketed locally; the flags service skips it rather than hash the
		// distinct id.
		if err == nil && matchResult != conditionNoMatch && conditionAggregation == nil && missingDeviceID && conditionNeedsBucketingHash(flag, condition) {
			inconclusiveReason = pickUnresolvedReason(inconclusiveReason, UnresolvedFlagReasonMissingContext)
			continue
		}

		switch matchResult {
		case conditionMatch:
			variantOverride := condition.Variant
			multivariates := flag.Filters.Multivariate

			if variantOverride != nil && multivariates != nil && multivariates.Variants != nil && containsVariant(multivariates.Variants, *variantOverride) {
				return *variantOverride, nil
			} else {
				return getMatchingVariant(flag, effectiveBucketingId), nil
			}
		case conditionOutOfRolloutBound:
			// The property filters matched (or there were none) but the rollout
			// excluded the user. When early_exit is enabled, mirror the server
			// engine by returning a definitive disabled result instead of
			// falling through to later condition groups. If a prior group was
			// inconclusive we can't decide locally, so return errInconclusiveMatch
			// to force a server fallback rather than continuing evaluation.
			if flag.Filters.EarlyExit {
				if inconclusiveReason != "" {
					return false, errInconclusiveMatch.withReason(inconclusiveReason)
				}
				return false, nil
			}
		case conditionNoMatch:
			// A property filter did not match: always fall through to the next
			// condition group, even when early_exit is enabled.
		}
	}

	if inconclusiveReason != "" {
		return false, errInconclusiveMatch.withReason(inconclusiveReason)
	}

	return false, nil
}

func uint8PtrEqual(a, b *uint8) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// conditionMatchResult is the tri-state outcome of evaluating a single
// condition group, mirroring the server-side (Rust) evaluation engine.
type conditionMatchResult int

const (
	// conditionMatch means the property filters matched and the rollout
	// included the user: the flag matches.
	conditionMatch conditionMatchResult = iota
	// conditionNoMatch means a property filter did not match: evaluation
	// always falls through to the next condition group.
	conditionNoMatch
	// conditionOutOfRolloutBound means the property filters matched (or the
	// group had none) but the rollout percentage excluded the user. With
	// early_exit enabled this short-circuits the flag to disabled.
	conditionOutOfRolloutBound
)

func (poller *FeatureFlagsPoller) isConditionMatch(
	flag FeatureFlag,
	bucketingId string,
	condition FeatureFlagCondition,
	aggregationGroupTypeIndex *uint8,
	properties Properties,
	knownAbsent propertyKeySet,
	cohorts map[string]PropertyGroup,
	flagsByKey map[string]FeatureFlag,
	evaluationCache map[string]interface{},
	inputs *flagEvaluationInputs,
	state *flagsState,
) (conditionMatchResult, error) {
	if len(condition.Properties) > 0 {
		var (
			isMatch bool
			err     error
		)
		// Filters in a condition have no defined order, so an inconclusive filter does not
		// stop the loop: a later filter can still rule the condition out or carry a
		// higher-precedence reason.
		var inconclusiveReason UnresolvedFlagReason
		var serverEvaluationErr *RequiresServerEvaluationError
		for _, prop := range condition.Properties {
			if prop.Type == "cohort" {
				isMatch, err = poller.matchCohort(prop, inputs.personPropertiesWithDistinctId(), inputs.knownAbsent.personSet(), cohorts, flagsByKey, evaluationCache, inputs, state)
			} else if prop.Type == "flag" {
				isMatch, err = poller.evaluateFlagDependency(prop, flagsByKey, evaluationCache, inputs, state)
			} else if readsOtherGroupType(prop, aggregationGroupTypeIndex) {
				isMatch, err = inputs.matchGroupFilterOfOtherGroupType(prop, state)
			} else if isPersonFilterInGroupCondition(prop, aggregationGroupTypeIndex) {
				isMatch, err = inputs.matchPersonFilter(prop, state)
			} else if isIndexlessGroupFilterInPersonCondition(prop, aggregationGroupTypeIndex) {
				isMatch, err = false, &InconclusiveMatchError{
					msg:    fmt.Sprintf("Can't evaluate a group filter on '%s' without group_type_index in a person condition locally", prop.Key),
					Reason: UnresolvedFlagReasonUnsupportedDefinition,
				}
			} else {
				filterKnownAbsent := knownAbsent
				if !conditionFilterUsesKnownAbsent(prop.Type, aggregationGroupTypeIndex) {
					filterKnownAbsent = nil
				}
				isMatch, err = matchPropertyWithKnownAbsentInContext(prop, properties, filterKnownAbsent, state.dateContext(), state.propertyMatchingVersion)
			}

			if err != nil {
				switch e := err.(type) {
				case *RequiresServerEvaluationError:
					// Fall back to the server only when this is the first filter that could
					// not be checked, as when the loop stopped there. After another
					// inconclusive filter, later conditions must still be able to resolve
					// the flag locally.
					if inconclusiveReason == "" {
						serverEvaluationErr = e
					}
					inconclusiveReason = pickUnresolvedReason(inconclusiveReason, e.Reason)
					continue
				case *InconclusiveMatchError:
					inconclusiveReason = pickUnresolvedReason(inconclusiveReason, e.Reason)
					continue
				default:
					// An earlier filter already left the condition undecided, so an
					// unexpected error here must not fail the whole flag.
					if inconclusiveReason != "" {
						continue
					}
					return conditionNoMatch, err
				}
			}
			// Legacy release conditions ignore the negation field. Cohort
			// leaves apply it themselves; flag filters use operators such
			// as is_not and not_in. An invalid regex is already a non-match.
			if !isMatch {
				return conditionNoMatch, nil
			}
		}

		if serverEvaluationErr != nil {
			return conditionNoMatch, serverEvaluationErr.withReason(inconclusiveReason)
		}
		if inconclusiveReason != "" {
			return conditionNoMatch, errInconclusiveMatch.withReason(inconclusiveReason)
		}
	}

	if condition.RolloutPercentage != nil {
		if checkIfSimpleFlagEnabled(flag.Key, bucketingId, *condition.RolloutPercentage) {
			return conditionMatch, nil
		}
		// Property filters matched (or there were none) but the rollout
		// percentage excluded the user.
		return conditionOutOfRolloutBound, nil
	}

	return conditionMatch, nil
}

// flagHasConditionFilterWithoutType reports a flag condition filter whose type is
// omitted, JSON null, or empty. The flags service's PropertyFilter requires a type, so
// it skips the whole flag instead of matching the filter against a person property.
func flagHasConditionFilterWithoutType(flag FeatureFlag) bool {
	for _, condition := range flag.Filters.Groups {
		for _, property := range condition.Properties {
			if property.Type == "" {
				return true
			}
		}
	}
	return false
}

// emptyUntypedDependencies is shared by snapshots with no untyped condition filters, so
// evaluation still uses the precomputed-lookup path without allocating per load.
var emptyUntypedDependencies = map[string]string{}

// buildUntypedDependencyLookup precomputes the flags whose dependency graph contains a
// flag with an untyped condition filter.
func buildUntypedDependencyLookup(flagsByKey map[string]FeatureFlag) map[string]string {
	hasUntyped := false
	for _, flag := range flagsByKey {
		if flagHasConditionFilterWithoutType(flag) {
			hasUntyped = true
			break
		}
	}
	if !hasUntyped {
		return emptyUntypedDependencies
	}
	lookup := make(map[string]string)
	for _, flag := range flagsByKey {
		if flagHasConditionFilterWithoutType(flag) || !flagHasFlagDependency(flag) {
			continue
		}
		if depFlagKey, ok := flagUntypedDependency(flag, flagsByKey); ok {
			lookup[flag.Key] = depFlagKey
		}
	}
	return lookup
}

func flagHasFlagDependency(flag FeatureFlag) bool {
	for _, condition := range flag.Filters.Groups {
		for _, property := range condition.Properties {
			if property.Type == "flag" {
				return true
			}
		}
	}
	return false
}

// flagUntypedDependency returns the key of a flag in flag's dependency graph whose
// definition has an untyped condition filter. The flags service drops such a flag and
// fails every flag that depends on it as a missing dependency.
func flagUntypedDependency(flag FeatureFlag, flagsByKey map[string]FeatureFlag) (string, bool) {
	if !flagHasFlagDependency(flag) {
		return "", false
	}
	if flagHasConditionFilterWithoutType(flag) {
		return flag.Key, true
	}
	visited := map[string]struct{}{flag.Key: {}}
	pending := []FeatureFlag{flag}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, condition := range current.Filters.Groups {
			for _, property := range condition.Properties {
				if property.Type != "flag" {
					continue
				}
				for _, key := range property.DependencyChain {
					if untypedKey, ok := enqueueUntypedDependency(key, flagsByKey, visited, &pending); ok {
						return untypedKey, true
					}
				}
				if untypedKey, ok := enqueueUntypedDependency(property.Key, flagsByKey, visited, &pending); ok {
					return untypedKey, true
				}
			}
		}
	}
	return "", false
}

func enqueueUntypedDependency(key string, flagsByKey map[string]FeatureFlag, visited map[string]struct{}, pending *[]FeatureFlag) (string, bool) {
	if _, seen := visited[key]; seen {
		return "", false
	}
	visited[key] = struct{}{}
	dep, ok := flagsByKey[key]
	if !ok {
		return "", false
	}
	if flagHasConditionFilterWithoutType(dep) {
		return key, true
	}
	*pending = append(*pending, dep)
	return "", false
}

func untypedDependencyError(depFlagKey string) *InconclusiveMatchError {
	return &InconclusiveMatchError{
		msg:    fmt.Sprintf("Cannot evaluate flag dependency '%s': %s", depFlagKey, errConditionFilterWithoutType.Error()),
		Reason: UnresolvedFlagReasonUnresolvedDependency,
	}
}

// propertyFilterTypeError rejects a filter type that is not matched against the person or
// group properties the caller passes. Cohort and flag filters have their own matching. An
// omitted, null, or empty type decodes to "" and is unsupported: the flags service can't
// parse such a filter, so a flag condition containing it is skipped as a whole. Any other
// type, such as "person_metadata" (a value /flags reads from the persons table, not from
// person properties), can't be evaluated locally: matching it against a caller property
// with the same key could disagree with /flags.
func propertyFilterTypeError(property FlagProperty) *InconclusiveMatchError {
	switch property.Type {
	case "person", "group":
		return nil
	case "":
		return &InconclusiveMatchError{
			msg:    fmt.Sprintf("Can't evaluate a filter on '%s' without a usable type locally", property.Key),
			Reason: UnresolvedFlagReasonUnsupportedDefinition,
		}
	}
	return &InconclusiveMatchError{
		msg:    fmt.Sprintf("Can't evaluate a '%s' filter on '%s' locally", property.Type, property.Key),
		Reason: UnresolvedFlagReasonUnsupportedDefinition,
	}
}

// readsOtherGroupType reports a group filter whose group_type_index names a group type
// other than the condition's aggregation.
func readsOtherGroupType(property FlagProperty, aggregationGroupTypeIndex *uint8) bool {
	if property.Type != "group" || property.GroupTypeIndex == nil {
		return false
	}
	return aggregationGroupTypeIndex == nil || *property.GroupTypeIndex != int(*aggregationGroupTypeIndex)
}

// isPersonFilterInGroupCondition reports a person filter in a condition aggregated on a
// group, which reads person properties rather than the group's.
func isPersonFilterInGroupCondition(property FlagProperty, aggregationGroupTypeIndex *uint8) bool {
	return isPersonFilterType(property.Type) && aggregationGroupTypeIndex != nil
}

// isPersonFilterType reports an explicit person filter type.
func isPersonFilterType(filterType string) bool {
	return filterType == "person"
}

// isIndexlessGroupFilterInPersonCondition reports a group condition filter without a
// group_type_index in a person-aggregated condition. It has no group type to read, so it
// can't be evaluated locally. Cohort leaves are evaluated differently and don't use this.
func isIndexlessGroupFilterInPersonCondition(property FlagProperty, aggregationGroupTypeIndex *uint8) bool {
	return property.Type == "group" && property.GroupTypeIndex == nil && aggregationGroupTypeIndex == nil
}

// matchPersonFilter matches a person filter against the person properties and person
// known-absent keys whatever the condition aggregates on, as the flags service routes
// it in PropertyContext::resolve_for_filter.
func (inputs *flagEvaluationInputs) matchPersonFilter(property FlagProperty, state *flagsState) (bool, error) {
	return matchPropertyWithKnownAbsentInContext(property, inputs.personPropertiesWithDistinctId(), inputs.knownAbsent.personSet(), state.dateContext(), state.propertyMatchingVersion)
}

// matchGroupFilterOfOtherGroupType matches a group filter against the properties and
// known-absent keys of the group type its group_type_index names, as the flags service
// routes it in PropertyContext::resolve_for_filter and filter_needs_partial_props.
func (inputs *flagEvaluationInputs) matchGroupFilterOfOtherGroupType(property FlagProperty, state *flagsState) (bool, error) {
	groupType, mapped := state.groups[strconv.Itoa(*property.GroupTypeIndex)]
	if !mapped {
		// The flags service can't tell which supplied group has this index, so with any
		// group context the filter doesn't match. Without it, the filter reads no properties.
		if inputs.hasGroupContext() {
			return false, nil
		}
		return matchPropertyWithKnownAbsentInContext(property, nil, propertyKeySet{property.Key: {}}, state.dateContext(), state.propertyMatchingVersion)
	}
	properties := inputs.groupProperties[groupType]
	knownAbsent := inputs.knownAbsent.groupSet(groupType)
	// Like the flags service, every supplied group key is the group's $group_key,
	// an unusable one included.
	if groupKey, supplied := inputs.groups[groupType]; supplied {
		if _, ok := properties["$group_key"]; !ok {
			properties = Properties{"$group_key": groupKey}.Merge(properties)
		}
	}
	// Without a usable key there is no group to load properties for, so the flags service
	// reads the supplied properties as complete and a missing key as absent.
	if _, usable := inputs.groupKey(groupType); !usable {
		if _, present := properties[property.Key]; !present {
			knownAbsent = propertyKeySet{property.Key: {}}
		}
	}
	return matchPropertyWithKnownAbsentInContext(property, properties, knownAbsent, state.dateContext(), state.propertyMatchingVersion)
}

// hasGroupContext reports a usable group key, or a group property other than an
// unusable $group_key, as the flags service decides request_has_group_context.
func (inputs *flagEvaluationInputs) hasGroupContext() bool {
	for groupType := range inputs.groups {
		if _, usable := inputs.groupKey(groupType); usable {
			return true
		}
	}
	for _, properties := range inputs.groupProperties {
		for key, value := range properties {
			if key != "$group_key" || isUsableGroupKeyValue(value) {
				return true
			}
		}
	}
	return false
}

// isUsableGroupKeyValue reports a non-empty string or a number, the group keys the
// flags service accepts.
func isUsableGroupKeyValue(value interface{}) bool {
	switch v := value.(type) {
	case string:
		return v != ""
	case json.Number, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	}
	return false
}

func matchProperty(property FlagProperty, properties Properties, matchingVersions ...int) (bool, error) {
	return matchPropertyWithKnownAbsent(property, properties, nil, matchingVersions...)
}

// matchPropertyWithKnownAbsent matches property like matchProperty, except that a key in
// knownAbsent is absent even when properties has a value for it.
func matchPropertyWithKnownAbsent(property FlagProperty, properties Properties, knownAbsent propertyKeySet, matchingVersions ...int) (bool, error) {
	return matchPropertyWithKnownAbsentInContext(property, properties, knownAbsent, dateContext{location: time.UTC}, matchingVersions...)
}

// matchPropertyWithKnownAbsentInContext matches property like
// matchPropertyWithKnownAbsent, reading dates in the effective timezone of ctx.
func matchPropertyWithKnownAbsentInContext(property FlagProperty, properties Properties, knownAbsent propertyKeySet, ctx dateContext, matchingVersions ...int) (bool, error) {
	if typeErr := propertyFilterTypeError(property); typeErr != nil {
		return false, typeErr
	}
	if _, listed := knownAbsent[property.Key]; listed {
		// An operator that local evaluation doesn't implement stays inconclusive.
		if _, ok := propertyOperators[property.Operator]; !ok {
			return false, &InconclusiveMatchError{msg: "Unknown operator: " + property.Operator, Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}
		// The flags service reads a JSON null condition value as omitted, and an omitted
		// value for a value-requiring operator stays inconclusive.
		if property.Value == nil && property.Operator != "is_set" && property.Operator != "is_not_set" {
			return false, errMissingConditionValue
		}
		// Like the flags service, resolve from the key's absence without parsing,
		// compiling or validating a present condition value.
		return knownAbsentPropertyMatch(property.Operator), nil
	}
	matched, err := matchPropertyValueInContext(property, properties, ctx, matchingVersions...)
	// An unusable filter outranks missing context, so check the filter before blaming the context.
	if inconclusiveErr, ok := err.(*InconclusiveMatchError); ok && inconclusiveErr.Reason == UnresolvedFlagReasonMissingContext {
		if filterErr := filterDefinitionError(property, matchingVersions...); filterErr != nil {
			return false, filterErr
		}
		if dateErr := dateConditionDefinitionError(property, ctx); dateErr != nil {
			return false, dateErr
		}
	}
	return matched, err
}

// dateConditionDefinitionError reports a date condition that cannot be read in the
// effective timezone, so it outranks missing context from a property value.
func dateConditionDefinitionError(property FlagProperty, ctx dateContext) *InconclusiveMatchError {
	if property.Operator != "is_date_before" && property.Operator != "is_date_after" {
		return nil
	}
	if _, err := validateDatesInContext(property.Value, ctx); err != nil {
		return &InconclusiveMatchError{msg: "Can't read date condition locally: " + err.Error(), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	}
	return nil
}

// propertyOperators lists the operators matchPropertyValue handles. An operator missing
// here makes filterDefinitionError report a working operator as unknown.
var propertyOperators = map[string]struct{}{
	"exact": {}, "is_not": {}, "is_set": {}, "is_not_set": {}, "icontains": {}, "not_icontains": {},
	"starts_with": {}, "not_starts_with": {}, "ends_with": {}, "not_ends_with": {}, "regex": {}, "not_regex": {},
	"gt": {}, "gte": {}, "lt": {}, "lte": {}, "is_date_before": {}, "is_date_after": {},
	"semver_eq": {}, "semver_neq": {}, "semver_gt": {}, "semver_gte": {}, "semver_lt": {}, "semver_lte": {},
	"semver_tilde": {}, "semver_caret": {}, "semver_wildcard": {},
}

// filterDefinitionError returns an unsupported_definition error when local evaluation
// cannot use a property filter whatever the call passes: an unknown operator, or a
// filter value the operator cannot use.
func filterDefinitionError(property FlagProperty, matchingVersions ...int) *InconclusiveMatchError {
	if _, ok := propertyOperators[property.Operator]; !ok {
		return &InconclusiveMatchError{msg: "Unknown operator: " + property.Operator, Reason: UnresolvedFlagReasonUnsupportedDefinition}
	}
	value := property.Value
	var err error
	switch property.Operator {
	case "exact", "is_not":
		if exactFilterAlwaysAmbiguous(value, matchingVersions...) {
			return errAmbiguousExactNumber
		}
	case "regex", "not_regex":
		if _, regexErr := getOrCompileRegex(valueToString(value)); isServerEvalError(regexErr) {
			return &InconclusiveMatchError{msg: regexErr.Error(), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}
	case "semver_eq", "semver_neq", "semver_gt", "semver_gte", "semver_lt", "semver_lte", "semver_tilde", "semver_caret", "semver_wildcard":
		valueStr, ok := value.(string)
		if !ok {
			return &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value must be a string, got %T", value), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}
		switch property.Operator {
		case "semver_tilde":
			_, _, err = computeTildeBounds(valueStr)
		case "semver_caret":
			_, _, err = computeCaretBounds(valueStr)
		case "semver_wildcard":
			_, _, err = computeWildcardBounds(valueStr)
		default:
			_, err = parseSemver(valueStr)
		}
		if err != nil {
			return &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not valid for operator %s", valueStr, property.Operator), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}
	}
	return nil
}

// exactFilterAlwaysAmbiguous reports an exact filter that is inconclusive for any
// value, because each number it compares with is an integral JSON number.
// It runs whenever an exact filter's property is missing, so it checks the numbers
// first to skip the lowercasing in isTruthyOrFalsyPropertyValue for string filters.
func exactFilterAlwaysAmbiguous(value interface{}, matchingVersions ...int) bool {
	if list, ok := value.([]interface{}); ok {
		if len(list) == 0 {
			return false
		}
		for _, item := range list {
			if !containsAmbiguousExactNumber(item) {
				return false
			}
		}
	} else if !containsAmbiguousExactNumber(value) {
		return false
	}
	explicitMatching := len(matchingVersions) > 0 && matchingVersions[0] == 2
	return explicitMatching || !isTruthyOrFalsyPropertyValue(value)
}

func matchPropertyValue(property FlagProperty, properties Properties, matchingVersions ...int) (bool, error) {
	return matchPropertyValueInContext(property, properties, dateContext{location: time.UTC}, matchingVersions...)
}

func matchPropertyValueInContext(property FlagProperty, properties Properties, ctx dateContext, matchingVersions ...int) (bool, error) {
	key := property.Key
	operator := property.Operator
	value := property.Value
	if _, ok := properties[key]; !ok {
		return false, errMissingPropertyValue
	}

	if operator == "is_not_set" {
		return false, nil
	}

	override_value := properties[key]

	if operator == "exact" || operator == "is_not" {
		matched, err := exactMatch(value, override_value, matchingVersions...)
		if err != nil {
			return false, err
		}
		if operator == "is_not" {
			return !matched, nil
		}
		return matched, nil
	}

	if operator == "is_set" {
		return true, nil
	}

	if override_value == nil {
		switch operator {
		case "icontains", "not_icontains", "starts_with", "not_starts_with", "ends_with", "not_ends_with", "regex", "not_regex":
			override_value = "null"
		}
	}

	if operator == "icontains" {
		return strings.Contains(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "not_icontains" {
		return !strings.Contains(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "starts_with" {
		return strings.HasPrefix(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "not_starts_with" {
		return !strings.HasPrefix(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "ends_with" {
		return strings.HasSuffix(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "not_ends_with" {
		return !strings.HasSuffix(asciiLower(valueToString(override_value)), asciiLower(valueToString(value))), nil
	}

	if operator == "regex" || operator == "not_regex" {
		r, err := getOrCompileRegex(valueToString(value))
		if err != nil {
			if isServerEvalError(err) {
				return false, err
			}
			// Invalid shared syntax fails both operators, without negation.
			return false, nil
		}
		input := valueToString(override_value)
		if r.asciiClasses {
			for _, c := range input {
				if c > 127 || c == '\v' {
					return false, errRegexRequiresServer
				}
			}
		}
		matched := r.MatchString(input)
		if operator == "not_regex" {
			matched = !matched
		}
		return matched, nil
	}

	if operator == "gt" {
		valueOrderable, overrideValueOrderable, err := validateOrderable(value, override_value)
		if err != nil {
			return false, err
		}

		return overrideValueOrderable > valueOrderable, nil
	}

	if operator == "lt" {
		valueOrderable, overrideValueOrderable, err := validateOrderable(value, override_value)
		if err != nil {
			return false, err
		}

		return overrideValueOrderable < valueOrderable, nil
	}

	if operator == "gte" {
		valueOrderable, overrideValueOrderable, err := validateOrderable(value, override_value)
		if err != nil {
			return false, err
		}

		return overrideValueOrderable >= valueOrderable, nil
	}

	if operator == "lte" {
		valueOrderable, overrideValueOrderable, err := validateOrderable(value, override_value)
		if err != nil {
			return false, err
		}

		return overrideValueOrderable <= valueOrderable, nil
	}

	if operator == "is_date_before" || operator == "is_date_after" {
		valueTime, err := validateDatesInContext(value, ctx)
		if err != nil {
			return false, &InconclusiveMatchError{msg: "Can't read date condition locally: " + err.Error(), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		overrideTime, err := validateDatesInContext(override_value, ctx)
		if err != nil {
			return false, &InconclusiveMatchError{msg: "Can't read date property locally: " + err.Error(), Reason: UnresolvedFlagReasonMissingContext}
		}

		if operator == "is_date_before" {
			return overrideTime.Before(valueTime), nil
		}

		return overrideTime.After(valueTime), nil
	}

	// Semver comparison operators
	if operator == "semver_eq" || operator == "semver_neq" ||
		operator == "semver_gt" || operator == "semver_gte" ||
		operator == "semver_lt" || operator == "semver_lte" {

		overrideStr, ok := override_value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("semver comparison requires string value, got %T", override_value), Reason: UnresolvedFlagReasonMissingContext}
		}

		overrideParsed, err := parseSemver(overrideStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("property value %q is not a valid semver", overrideStr), Reason: UnresolvedFlagReasonMissingContext}
		}

		valueStr, ok := value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value must be a string, got %T", value), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		valueParsed, err := parseSemver(valueStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not a valid semver", valueStr), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		cmp := overrideParsed.compareTo(valueParsed)

		switch operator {
		case "semver_eq":
			return cmp == 0, nil
		case "semver_neq":
			return cmp != 0, nil
		case "semver_gt":
			return cmp > 0, nil
		case "semver_gte":
			return cmp >= 0, nil
		case "semver_lt":
			return cmp < 0, nil
		case "semver_lte":
			return cmp <= 0, nil
		}
	}

	if operator == "semver_tilde" {
		overrideStr, ok := override_value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("semver comparison requires string value, got %T", override_value), Reason: UnresolvedFlagReasonMissingContext}
		}

		overrideParsed, err := parseSemver(overrideStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("property value %q is not a valid semver", overrideStr), Reason: UnresolvedFlagReasonMissingContext}
		}

		valueStr, ok := value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value must be a string, got %T", value), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		lower, upper, err := computeTildeBounds(valueStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not valid for tilde operator", valueStr), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		// Check: lower <= override < upper
		return overrideParsed.compareTo(lower) >= 0 && overrideParsed.compareTo(upper) < 0, nil
	}

	if operator == "semver_caret" {
		overrideStr, ok := override_value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("semver comparison requires string value, got %T", override_value), Reason: UnresolvedFlagReasonMissingContext}
		}

		overrideParsed, err := parseSemver(overrideStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("property value %q is not a valid semver", overrideStr), Reason: UnresolvedFlagReasonMissingContext}
		}

		valueStr, ok := value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value must be a string, got %T", value), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		lower, upper, err := computeCaretBounds(valueStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not valid for caret operator", valueStr), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		// Check: lower <= override < upper
		return overrideParsed.compareTo(lower) >= 0 && overrideParsed.compareTo(upper) < 0, nil
	}

	if operator == "semver_wildcard" {
		overrideStr, ok := override_value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("semver comparison requires string value, got %T", override_value), Reason: UnresolvedFlagReasonMissingContext}
		}

		overrideParsed, err := parseSemver(overrideStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("property value %q is not a valid semver", overrideStr), Reason: UnresolvedFlagReasonMissingContext}
		}

		valueStr, ok := value.(string)
		if !ok {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value must be a string, got %T", value), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		lower, upper, err := computeWildcardBounds(valueStr)
		if err != nil {
			return false, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not valid for wildcard operator", valueStr), Reason: UnresolvedFlagReasonUnsupportedDefinition}
		}

		// Check: lower <= override < upper
		return overrideParsed.compareTo(lower) >= 0 && overrideParsed.compareTo(upper) < 0, nil
	}

	// A new operator above also needs an entry in propertyOperators.
	return false, &InconclusiveMatchError{msg: "Unknown operator: " + operator, Reason: UnresolvedFlagReasonUnsupportedDefinition}

}

func validateOrderable(firstValue interface{}, secondValue interface{}) (float64, float64, error) {
	convertedFirstValue, err := interfaceToFloat(firstValue)
	if err != nil {
		errMessage := "value 1 is not orderable"
		return 0, 0, errors.New(errMessage)
	}
	convertedSecondValue, err := interfaceToFloat(secondValue)
	if err != nil {
		errMessage := "value 2 is not orderable"
		return 0, 0, errors.New(errMessage)
	}

	return convertedFirstValue, convertedSecondValue, nil
}

func validateDatesInContext(value interface{}, ctx dateContext) (time.Time, error) {
	dateStr, ok := value.(string)
	if !ok {
		return time.Time{}, errors.New("date comparison requires string values")
	}

	parsedTime, err := parseDateInContext(dateStr, ctx)
	if err != nil {
		return time.Time{}, err
	}

	return parsedTime, nil
}

// parseDate parses a date in UTC. Local evaluation uses parseDateInContext with
// the project's timezone.
func parseDate(dateStr string) (time.Time, error) {
	return parseDateInContext(dateStr, dateContext{location: time.UTC})
}

// parseRelativeDate parses a relative date lookback in UTC.
func parseRelativeDate(dateStr string) (time.Time, error) {
	return parseRelativeDateInContext(dateStr, dateContext{location: time.UTC})
}

// subtractMonths steps back one month at a time and clamps the day after every
// step, as the SDK spec requires: March 31 minus two months is January 28.
// time.AddDate would normalize February 31 forward into March.
func subtractMonths(t time.Time, months int) time.Time {
	year, month, day := t.Date()
	// Every month has at least 28 days, so nothing can clamp further after that.
	for step := 1; step <= months && day > 28; step++ {
		// Day 0 of a month is the last day of the month before it.
		lastDay := time.Date(year, month-time.Month(step)+1, 0, 0, 0, 0, 0, time.UTC).Day()
		if lastDay < day {
			day = lastDay
		}
	}
	hour, minute, second := t.Clock()
	return time.Date(year, month-time.Month(months), day, hour, minute, second, t.Nanosecond(), t.Location())
}

func subtractYears(t time.Time, years int) time.Time {
	year, month, day := t.Date()
	// The year before a leap year is never a leap year, so February 29 clamps
	// on the first step and stays on the 28th.
	if years > 0 && month == time.February && day == 29 {
		day = 28
	}
	hour, minute, second := t.Clock()
	return time.Date(year-years, month, day, hour, minute, second, t.Nanosecond(), t.Location())
}

// semverTuple represents a parsed semantic version as (major, minor, patch).
type semverTuple struct {
	major, minor, patch int
}

// compareTo returns -1 if s < other, 0 if s == other, 1 if s > other.
func (s semverTuple) compareTo(other semverTuple) int {
	if s.major != other.major {
		if s.major < other.major {
			return -1
		}
		return 1
	}
	if s.minor != other.minor {
		if s.minor < other.minor {
			return -1
		}
		return 1
	}
	if s.patch != other.patch {
		if s.patch < other.patch {
			return -1
		}
		return 1
	}
	return 0
}

// parseSemverNumeric parses a single numeric identifier, rejecting leading
// zeros per semver 2.0.0 §2 (numeric identifiers MUST NOT include them).
func parseSemverNumeric(part string) (int, error) {
	if part == "" {
		return 0, errors.New("empty numeric identifier")
	}
	if len(part) > 1 && part[0] == '0' {
		return 0, fmt.Errorf("numeric identifier has leading zero: '%s'", part)
	}
	return strconv.Atoi(part)
}

// parseSemver parses a version string into a semverTuple.
// Parsing rules:
// 1. Strip leading/trailing whitespace
// 2. Strip v or V prefix
// 3. Strip pre-release and build metadata suffixes (split on - or +)
// 4. Split on . and parse first 3 components as integers
// 5. Default missing components to 0
// 6. Ignore extra components beyond the third
// 7. Return error for invalid input (including numeric identifiers with leading zeros)
func parseSemver(value string) (semverTuple, error) {
	text := strings.TrimSpace(value)

	// Strip v/V prefix
	if len(text) > 0 && (text[0] == 'v' || text[0] == 'V') {
		text = text[1:]
	}

	if text == "" {
		return semverTuple{}, errors.New("invalid semver: empty string")
	}

	// Find the core version (before any - or +)
	// We need to validate the core before stripping suffixes
	coreEnd := len(text)
	if idx := strings.Index(text, "-"); idx >= 0 {
		coreEnd = idx
	}
	if idx := strings.Index(text, "+"); idx >= 0 && idx < coreEnd {
		coreEnd = idx
	}
	core := text[:coreEnd]

	if core == "" {
		return semverTuple{}, errors.New("invalid semver: empty version before suffix")
	}

	parts := strings.Split(core, ".")
	if len(parts) == 0 || parts[0] == "" {
		return semverTuple{}, errors.New("invalid semver: no version components")
	}

	major, err := parseSemverNumeric(parts[0])
	if err != nil {
		return semverTuple{}, fmt.Errorf("invalid semver: major version '%s': %w", parts[0], err)
	}

	minor := 0
	if len(parts) > 1 {
		if parts[1] == "" {
			return semverTuple{}, errors.New("invalid semver: empty minor version component")
		}
		minor, err = parseSemverNumeric(parts[1])
		if err != nil {
			return semverTuple{}, fmt.Errorf("invalid semver: minor version '%s': %w", parts[1], err)
		}
	}

	patch := 0
	if len(parts) > 2 {
		if parts[2] == "" {
			return semverTuple{}, errors.New("invalid semver: empty patch version component")
		}
		patch, err = parseSemverNumeric(parts[2])
		if err != nil {
			return semverTuple{}, fmt.Errorf("invalid semver: patch version '%s': %w", parts[2], err)
		}
	}

	return semverTuple{major: major, minor: minor, patch: patch}, nil
}

// computeTildeBounds computes the bounds for the tilde (~) operator.
// ~X.Y.Z means >=X.Y.Z and <X.(Y+1).0
func computeTildeBounds(value string) (lower, upper semverTuple, err error) {
	parsed, err := parseSemver(value)
	if err != nil {
		return semverTuple{}, semverTuple{}, err
	}
	lower = parsed
	upper = semverTuple{major: parsed.major, minor: parsed.minor + 1, patch: 0}
	return lower, upper, nil
}

// computeCaretBounds computes the bounds for the caret (^) operator.
// ^X.Y.Z where:
// - X > 0: >=X.Y.Z <(X+1).0.0
// - X == 0, Y > 0: >=0.Y.Z <0.(Y+1).0
// - X == 0, Y == 0: >=0.0.Z <0.0.(Z+1)
func computeCaretBounds(value string) (lower, upper semverTuple, err error) {
	parsed, err := parseSemver(value)
	if err != nil {
		return semverTuple{}, semverTuple{}, err
	}
	lower = parsed

	if parsed.major > 0 {
		upper = semverTuple{major: parsed.major + 1, minor: 0, patch: 0}
	} else if parsed.minor > 0 {
		upper = semverTuple{major: 0, minor: parsed.minor + 1, patch: 0}
	} else {
		upper = semverTuple{major: 0, minor: 0, patch: parsed.patch + 1}
	}
	return lower, upper, nil
}

// computeWildcardBounds computes the bounds for the wildcard (*) operator.
// X.* means >=X.0.0 <(X+1).0.0
// X.Y.* means >=X.Y.0 <X.(Y+1).0
func computeWildcardBounds(value string) (lower, upper semverTuple, err error) {
	text := strings.TrimSpace(value)

	// Strip v/V prefix
	if len(text) > 0 && (text[0] == 'v' || text[0] == 'V') {
		text = text[1:]
	}

	// Remove wildcards and trailing dots
	text = strings.ReplaceAll(text, "*", "")
	text = strings.TrimRight(text, ".")

	if text == "" {
		return semverTuple{}, semverTuple{}, errors.New("invalid wildcard pattern: empty after removing wildcards")
	}

	parts := strings.Split(text, ".")
	// Filter out empty parts
	var nonEmptyParts []string
	for _, p := range parts {
		if p != "" {
			nonEmptyParts = append(nonEmptyParts, p)
		}
	}

	if len(nonEmptyParts) == 0 {
		return semverTuple{}, semverTuple{}, errors.New("invalid wildcard pattern: no version components")
	}

	major, err := parseSemverNumeric(nonEmptyParts[0])
	if err != nil {
		return semverTuple{}, semverTuple{}, fmt.Errorf("invalid wildcard pattern: major version '%s': %w", nonEmptyParts[0], err)
	}

	if len(nonEmptyParts) == 1 {
		// X.* pattern
		lower = semverTuple{major: major, minor: 0, patch: 0}
		upper = semverTuple{major: major + 1, minor: 0, patch: 0}
		return lower, upper, nil
	}

	minor, err := parseSemverNumeric(nonEmptyParts[1])
	if err != nil {
		return semverTuple{}, semverTuple{}, fmt.Errorf("invalid wildcard pattern: minor version '%s': %w", nonEmptyParts[1], err)
	}

	if len(nonEmptyParts) == 2 {
		// X.Y.* pattern
		lower = semverTuple{major: major, minor: minor, patch: 0}
		upper = semverTuple{major: major, minor: minor + 1, patch: 0}
		return lower, upper, nil
	}

	// X.Y.Z.* pattern - treat as X.Y.Z to X.Y.(Z+1)
	patch, err := parseSemverNumeric(nonEmptyParts[2])
	if err != nil {
		return semverTuple{}, semverTuple{}, fmt.Errorf("invalid wildcard pattern: patch version '%s': %w", nonEmptyParts[2], err)
	}
	lower = semverTuple{major: major, minor: minor, patch: patch}
	upper = semverTuple{major: major, minor: minor, patch: patch + 1}
	return lower, upper, nil
}

func interfaceToFloat(val interface{}) (float64, error) {
	var i float64
	switch t := val.(type) {
	case int:
		i = float64(t)
	case int8:
		i = float64(t)
	case int16:
		i = float64(t)
	case int32:
		i = float64(t)
	case int64:
		i = float64(t)
	case float32:
		i = float64(t)
	case float64:
		i = float64(t)
	case uint:
		i = float64(t)
	case uint8:
		i = float64(t)
	case uint16:
		i = float64(t)
	case uint32:
		i = float64(t)
	case uint64:
		i = float64(t)
	case string:
		// The flags API stores a numeric comparison operand as a string, and every other SDK
		// parses that form. Without this the value is not orderable and the caller falls back
		// to the API for a flag it could evaluate locally.
		parsed, err := strconv.ParseFloat(t, 64)
		// ParseFloat accepts "NaN" and "Inf". A NaN comparison is false whichever way it is
		// asked, so accepting one would answer the condition instead of falling back.
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0.0, errors.New("argument not orderable")
		}
		i = parsed
	case json.Number:
		// A number decoded with UseNumber. Same NaN and Inf rule as the string form.
		parsed, err := strconv.ParseFloat(string(t), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0.0, errors.New("argument not orderable")
		}
		i = parsed
	default:
		errMessage := "argument not orderable"
		return 0.0, errors.New(errMessage)
	}

	return i, nil
}

// exactMatch defaults to the flags service's legacy boolean-array precedence.
// Only version 2 uses explicit equality, retaining empty-array truthiness.
// Integral float64 filter values are inconclusive
// because JSON decoding collapses integer and floating-point number kinds.
func exactMatch(value interface{}, overrideValue interface{}, matchingVersions ...int) (bool, error) {
	explicitMatching := len(matchingVersions) > 0 && matchingVersions[0] == 2
	if !explicitMatching && isTruthyOrFalsyPropertyValue(value) {
		return isTruthyPropertyValue(value) == isTruthyPropertyValue(overrideValue), nil
	}

	if list, ok := value.([]interface{}); ok {
		if len(list) == 0 {
			return isTruthyPropertyValue(overrideValue), nil
		}
		hadAmbiguousNumber := false
		overrideStr := unicodeLower(exactValueToString(overrideValue))
		for _, item := range list {
			if containsAmbiguousExactNumber(item) {
				hadAmbiguousNumber = true
				continue
			}
			if unicodeLower(exactValueToString(item)) == overrideStr {
				return true, nil
			}
		}
		if hadAmbiguousNumber {
			return false, errAmbiguousExactNumber
		}
		return false, nil
	}

	if containsAmbiguousExactNumber(value) {
		return false, errAmbiguousExactNumber
	}
	return unicodeLower(exactValueToString(value)) == unicodeLower(exactValueToString(overrideValue)), nil
}

func isTruthyOrFalsyPropertyValue(value interface{}) bool {
	switch typed := value.(type) {
	case bool:
		return true
	case string:
		lowered := unicodeLower(typed)
		return lowered == "true" || lowered == "false"
	case []interface{}:
		for _, item := range typed {
			if !isTruthyOrFalsyPropertyValue(item) {
				return false
			}
		}
		return true
	default:
		if array, ok := normalizeJSONArray(value); ok {
			return isTruthyOrFalsyPropertyValue(array)
		}
		return false
	}
}

func isTruthyPropertyValue(value interface{}) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return unicodeLower(typed) == "true"
	case []interface{}:
		for _, item := range typed {
			if !isTruthyPropertyValue(item) {
				return false
			}
		}
		return true
	default:
		if array, ok := normalizeJSONArray(value); ok {
			return isTruthyPropertyValue(array)
		}
		return false
	}
}

func normalizeJSONArray(value interface{}) ([]interface{}, bool) {
	decoded, ok := normalizeJSONValue(value)
	if !ok {
		return nil, false
	}
	array, ok := decoded.([]interface{})
	return array, ok
}

func normalizeJSONValue(value interface{}) (interface{}, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded interface{}
	if err := decoder.Decode(&decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

func containsAmbiguousExactNumber(value interface{}) bool {
	if value == nil {
		return false
	}

	reflected := reflect.ValueOf(value)
	for reflected.Kind() == reflect.Interface || reflected.Kind() == reflect.Pointer {
		if reflected.IsNil() {
			return false
		}
		reflected = reflected.Elem()
	}

	switch reflected.Kind() {
	case reflect.Float64:
		floatValue := reflected.Float()
		return !math.IsNaN(floatValue) && !math.IsInf(floatValue, 0) && math.Trunc(floatValue) == floatValue
	case reflect.Array, reflect.Slice:
		for index := 0; index < reflected.Len(); index++ {
			if containsAmbiguousExactNumber(reflected.Index(index).Interface()) {
				return true
			}
		}
	case reflect.Map:
		iterator := reflected.MapRange()
		for iterator.Next() {
			if containsAmbiguousExactNumber(iterator.Value().Interface()) {
				return true
			}
		}
	case reflect.Struct:
		for index := 0; index < reflected.NumField(); index++ {
			field := reflected.Field(index)
			if field.CanInterface() && containsAmbiguousExactNumber(field.Interface()) {
				return true
			}
		}
	}
	return false
}

func unicodeLower(value string) string {
	// Casers may be stateful and cannot be shared between evaluator goroutines.
	return cases.Lower(language.Und).String(validUTF8(value))
}

// validUTF8 replaces each invalid byte with U+FFFD, matching how values are
// JSON-encoded for the flags service. golang.org/x/text before v0.39.0 can loop
// forever on invalid UTF-8 (GO-2026-5970), and v0.39.0 requires Go 1.25.
func validUTF8(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	var builder strings.Builder
	builder.Grow(len(value) + 2*utf8.UTFMax)
	for _, character := range value {
		builder.WriteRune(character)
	}
	return builder.String()
}

func asciiLower(value string) string {
	lowered := []byte(value)
	for i, character := range lowered {
		if character >= 'A' && character <= 'Z' {
			lowered[i] = character + ('a' - 'A')
		}
	}
	return string(lowered)
}

func containsVariant(variantList []FlagVariant, key string) bool {
	for _, variant := range variantList {
		if variant.Key == key {
			return true
		}
	}
	return false
}

// flagHasDependencies returns true if any condition in the flag references another flag
// or cohort, requiring an evaluationCache for dependency resolution.
func flagHasDependencies(flag FeatureFlag) bool {
	for _, group := range flag.Filters.Groups {
		for _, prop := range group.Properties {
			if prop.Type == "flag" || prop.Type == "cohort" {
				return true
			}
		}
	}
	return false
}

// flagHasPersonProperties returns true if any condition in the flag checks person properties.
// When false, local evaluation can skip constructing person-property context for the flag.
func flagHasPersonProperties(flag FeatureFlag) bool {
	for _, group := range flag.Filters.Groups {
		if len(group.Properties) > 0 {
			return true
		}
	}
	return false
}

// variantToString converts a flag variant value to its string key for payload lookup.
// Flag variants are always bool or string, so we avoid fmt.Sprintf overhead.
// valueToString converts an interface{} value to string without fmt.Sprint allocation
// for common types (string, int, float64). Used for cohort ID lookup.
func valueToString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case bool:
		return strconv.FormatBool(val)
	default:
		return fmt.Sprint(v)
	}
}

// exactValueToString mirrors serde_json::Value::to_string for representable JSON
// values, except that top-level strings remain unquoted like the flags service helper.
func exactValueToString(value interface{}) string {
	if value != nil && reflect.ValueOf(value).Kind() == reflect.String {
		return reflect.ValueOf(value).String()
	}

	if !isDirectCanonicalValue(value) {
		if normalized, ok := normalizeJSONValue(value); ok {
			if stringValue, ok := normalized.(string); ok {
				return stringValue
			}
			if stringValue, ok := canonicalJSONValue(normalized); ok {
				return stringValue
			}
		}
	}

	if stringValue, ok := canonicalJSONValue(value); ok {
		return stringValue
	}
	return fmt.Sprint(value)
}

func isDirectCanonicalValue(value interface{}) bool {
	switch value.(type) {
	case nil, string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, json.Number,
		[]interface{}, map[string]interface{}:
		return true
	default:
		return false
	}
}

// serdeJSONString quotes s with serde_json's escaping, which leaves HTML characters,
// U+2028 and U+2029 unescaped. Invalid UTF-8 becomes U+FFFD, as it does when the
// property is sent to PostHog.
func serdeJSONString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				const hex = "0123456789abcdef"
				b.WriteString(`\u00`)
				b.WriteByte(hex[r>>4])
				b.WriteByte(hex[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func canonicalJSONValue(value interface{}) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "null", true
	case string:
		return serdeJSONString(typed), true
	case bool:
		return strconv.FormatBool(typed), true
	case int:
		return strconv.Itoa(typed), true
	case int8:
		return strconv.FormatInt(int64(typed), 10), true
	case int16:
		return strconv.FormatInt(int64(typed), 10), true
	case int32:
		return strconv.FormatInt(int64(typed), 10), true
	case int64:
		return strconv.FormatInt(typed, 10), true
	case uint:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint8:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint16:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint32:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint64:
		return strconv.FormatUint(typed, 10), true
	case float32:
		return serdeFloatString(float64(typed), 32)
	case float64:
		return serdeFloatString(typed, 64)
	case json.Number:
		number := typed.String()
		if !strings.ContainsAny(number, ".eE") {
			return number, true
		}
		floatValue, err := typed.Float64()
		if err != nil {
			return "", false
		}
		return serdeFloatString(floatValue, 64)
	case []interface{}:
		values := make([]string, len(typed))
		for index, item := range typed {
			encoded, ok := canonicalJSONValue(item)
			if !ok {
				return "", false
			}
			values[index] = encoded
		}
		return "[" + strings.Join(values, ",") + "]", true
	case map[string]interface{}:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		values := make([]string, 0, len(keys))
		for _, key := range keys {
			encodedKey := serdeJSONString(key)
			encodedValue, ok := canonicalJSONValue(typed[key])
			if !ok {
				return "", false
			}
			values = append(values, encodedKey+":"+encodedValue)
		}
		return "{" + strings.Join(values, ",") + "}", true
	default:
		decoded, ok := normalizeJSONValue(value)
		if !ok {
			return "", false
		}
		return canonicalJSONValue(decoded)
	}
}

func serdeFloatString(value float64, bitSize int) (string, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "", false
	}

	absolute := math.Abs(value)
	if absolute != 0 && (absolute < 1e-6 || absolute >= 1e16) {
		formatted := strconv.FormatFloat(value, 'e', -1, bitSize)
		exponentIndex := strings.LastIndexByte(formatted, 'e')
		exponent, err := strconv.Atoi(formatted[exponentIndex+1:])
		if err != nil {
			return "", false
		}
		return formatted[:exponentIndex] + "e" + fmt.Sprintf("%+d", exponent), true
	}

	formatted := strconv.FormatFloat(value, 'f', -1, bitSize)
	if math.Trunc(value) == value {
		formatted += ".0"
	}
	return formatted, true
}

func variantToString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case bool:
		if val {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// extracted as a regular func for testing purposes
func checkIfSimpleFlagEnabled(key, bucketingId string, rolloutPercentage float64) bool {
	hash := calculateHash(key, bucketingId, "")
	return hash <= rolloutPercentage/100.
}

// calculateHash computes a deterministic hash value in [0, 1) for flag bucketing.
// The input is: key + "." + distinctId + salt.
// The "." separator is appended internally so callers don't need to concatenate.
func calculateHash(key, distinctId, salt string) float64 {
	return calculateHashWithSeparator(key, ".", distinctId, salt)
}

// calculateHashWithSeparator computes the bucketing hash for key + separator +
// distinctId + salt. Holdouts join with "-" rather than the "." used by flag
// rollouts, and the separator decides which population is selected, so it is
// explicit rather than assumed.
func calculateHashWithSeparator(key, separator, distinctId, salt string) float64 {
	// Build the input in a stack-allocated buffer to avoid heap allocations.
	// sha1.Sum takes a complete []byte and returns a [20]byte — no heap escapes.
	totalLen := len(key) + len(separator) + len(distinctId) + len(salt)
	var buf [256]byte
	var input []byte
	if totalLen <= len(buf) {
		input = buf[:0]
	} else {
		input = make([]byte, 0, totalLen)
	}
	input = append(input, key...)
	input = append(input, separator...)
	input = append(input, distinctId...)
	input = append(input, salt...)

	digest := sha1.Sum(input)
	return float64(binary.BigEndian.Uint64(digest[:8])>>4) / LONG_SCALE
}

// holdoutHash computes holdout membership for a bucketing value. Neither the
// flag key nor the holdout id takes part, so the same identity lands in the
// same holdout population across every flag, matching the server.
func holdoutHash(bucketingValue string) float64 {
	return calculateHashWithSeparator("holdout", "-", bucketingValue, "")
}

// getHoldoutVariant returns the synthetic "holdout-<id>" variant when the flag
// has a usable holdout and the identity falls inside it. The server clamps
// out-of-range percentages rather than rejecting them, and treats 100 as
// everyone without hashing, so a full holdout cannot miss on a hash boundary.
//
// A partial holdout on a device-bucketed person flag needs the device id;
// hashing the distinct id instead would put an unrelated identity in the
// holdout, so the evaluation stays inconclusive. Group flags ignore the
// bucketing identifier and hash the group key.
func getHoldoutVariant(flag FeatureFlag, distinctId string, deviceId *string) (variant string, held bool, err error) {
	holdout := flag.Filters.Holdout
	if holdout == nil || holdout.ID == nil || holdout.ExclusionPercentage == nil {
		return "", false, nil
	}
	holdoutID, ok := holdoutIDToString(holdout.ID)
	if !ok {
		return "", false, nil
	}

	percentage := math.Min(math.Max(*holdout.ExclusionPercentage, 0), 100)
	if percentage != 100 {
		if flag.Filters.AggregationGroupTypeIndex == nil && isMissingDeviceID(flag, deviceId) {
			return "", false, errHoldoutMissingDeviceID.withReason(UnresolvedFlagReasonMissingContext)
		}
		if holdoutHash(getBucketingID(flag, distinctId, deviceId)) > percentage/100 {
			return "", false, nil
		}
	}
	return "holdout-" + holdoutID, true, nil
}

// holdoutExcludesAnyone reports a usable holdout whose exclusion percentage is above 0.
func holdoutExcludesAnyone(flag FeatureFlag) bool {
	holdout := flag.Filters.Holdout
	if holdout == nil || holdout.ID == nil || holdout.ExclusionPercentage == nil {
		return false
	}
	if _, ok := holdoutIDToString(holdout.ID); !ok {
		return false
	}
	return *holdout.ExclusionPercentage > 0
}

// holdoutIDToString renders a holdout id for the synthetic variant key. The API
// sends a number, but a string is accepted too; anything else is unusable.
func holdoutIDToString(holdoutID interface{}) (string, bool) {
	switch id := holdoutID.(type) {
	case string:
		return id, true
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		encoded, err := json.Marshal(id)
		if err != nil {
			return "", false
		}
		return string(encoded), true
	default:
		return "", false
	}
}

// GetFeatureFlags returns the locally loaded feature flag definitions.
// It waits for the initial poll to complete and returns an error if flags were not loaded.
func (poller *FeatureFlagsPoller) GetFeatureFlags() ([]FeatureFlag, error) {
	state, err := poller.getLoadedState()
	if err != nil {
		return nil, err
	}
	return state.featureFlags, nil
}

func (poller *FeatureFlagsPoller) getLoadedState() (*flagsState, error) {
	// When channel is open this will block. When channel is closed it will immediately exit.
	<-poller.firstFeatureFlagRequestFinished
	poller.retryFailedLoad()

	// Lock-free read of state
	state := poller.state.Load()
	if state == nil || state.featureFlags == nil {
		// There was an error with initial flag fetching
		return nil, errors.New("flags were not successfully fetched yet")
	}

	return state, nil
}

// getState returns the current flags state or nil if not initialized.
// This is a lock-free read.
func (poller *FeatureFlagsPoller) getState() *flagsState {
	return poller.state.Load()
}

// getCohorts returns the current cohorts map or an empty map if not initialized.
func (poller *FeatureFlagsPoller) getCohorts() map[string]PropertyGroup {
	return stateMapOrEmpty(poller.getState(), func(state *flagsState) map[string]PropertyGroup { return state.cohorts })
}

// preParseCohortValues converts raw []any values in cohort PropertyGroups into
// typed parsedPropertyValue slices, avoiding per-evaluation reconstruction from map[string]any.
func preParseCohortValues(cohorts map[string]PropertyGroup) map[string]PropertyGroup {
	if cohorts == nil {
		return cohorts
	}
	result := make(map[string]PropertyGroup, len(cohorts))
	for k, pg := range cohorts {
		result[k] = preParsePG(pg)
	}
	return result
}

func preParsePG(pg PropertyGroup) PropertyGroup {
	if len(pg.Values) == 0 {
		return pg
	}
	parsed := make([]parsedPropertyValue, 0, len(pg.Values))
	for _, value := range pg.Values {
		prop, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, hasValues := prop["values"]; hasValues {
			// Nested PropertyGroup — recurse
			childPG := PropertyGroup{
				Type:   getSafeProp[string](prop, "type"),
				Values: getSafeProp[[]any](prop, "values"),
			}
			childPG = preParsePG(childPG)
			parsed = append(parsed, parsedPropertyValue{
				IsGroup: true,
				Group:   childPG,
			})
		} else {
			// FlagProperty
			parsed = append(parsed, parsedPropertyValue{
				Property: FlagProperty{
					Key:             getSafeProp[string](prop, "key"),
					Operator:        getSafeProp[string](prop, "operator"),
					Value:           getSafeProp[any](prop, "value"),
					Type:            getSafeProp[string](prop, "type"),
					Negation:        getSafeProp[bool](prop, "negation"),
					DependencyChain: parseDependencyChain(prop["dependency_chain"]),
				},
			})
		}
	}
	pg.ParsedValues = parsed
	return pg
}

// parseDependencyChain handles both typed helper inputs and JSON-decoded cohort leaves.
// Malformed chains remain nil so dependency evaluation treats them as inconclusive.
func parseDependencyChain(value any) []string {
	if chain, ok := value.([]string); ok {
		return chain
	}
	values, ok := value.([]any)
	if !ok {
		return nil
	}
	chain := make([]string, len(values))
	for i, value := range values {
		key, ok := value.(string)
		if !ok {
			return nil
		}
		chain[i] = key
	}
	return chain
}

// preDecodePayloads converts json.RawMessage payloads to strings once at load time,
// so evaluations can use the decoded strings directly without per-call allocation.
func preDecodePayloads(flags []FeatureFlag, logger Logger) {
	for i := range flags {
		if len(flags[i].Filters.Payloads) > 0 {
			decoded := make(map[string]string, len(flags[i].Filters.Payloads))
			for k, raw := range flags[i].Filters.Payloads {
				// A payload that is not valid JSON is left out entirely, so the
				// getters report no payload instead of returning a string the
				// caller cannot decode.
				s, payloadErr := decodePayload(raw)
				if payloadErr != nil {
					if logger != nil {
						logger.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s (%s) - %s", flags[i].Key, k, payloadErr)
					}
					continue
				}
				decoded[k] = s
			}
			flags[i].Filters.DecodedPayloads = decoded
		}
		// Pre-compute variant lookup table for multivariate flags
		flags[i].Filters.VariantLookupTable = getVariantLookupTable(flags[i])
	}
}

// buildFlagsByKey creates a map from flag key to FeatureFlag for O(1) lookups.
func buildFlagsByKey(flags []FeatureFlag) map[string]FeatureFlag {
	m := make(map[string]FeatureFlag, len(flags))
	for _, f := range flags {
		m[f.Key] = f
	}
	return m
}

// getFlagsByKey returns the pre-built flags-by-key index or nil if not initialized.
func (poller *FeatureFlagsPoller) getFlagsByKey() map[string]FeatureFlag {
	state := poller.state.Load()
	if state == nil {
		return nil
	}
	return state.flagsByKey
}

// getGroups returns the current groups map or an empty map if not initialized.
func (poller *FeatureFlagsPoller) getGroups() map[string]string {
	return stateMapOrEmpty(poller.getState(), func(state *flagsState) map[string]string { return state.groups })
}

func stateMapOrEmpty[K comparable, V any](state *flagsState, getMap func(*flagsState) map[K]V) map[K]V {
	if state == nil {
		return map[K]V{}
	}
	m := getMap(state)
	if m == nil {
		return map[K]V{}
	}
	return m
}

func (poller *FeatureFlagsPoller) localEvaluationFlags(headers http.Header, etag string) (*http.Response, context.CancelFunc, error) {
	u := url.URL(*poller.localEvalUrl)
	searchParams := u.Query()
	searchParams.Add("token", poller.projectApiKey)
	searchParams.Add("send_cohorts", "true")
	u.RawQuery = searchParams.Encode()

	if etag != "" {
		headers.Set("If-None-Match", etag)
	}

	return poller.request("GET", u.String(), nil, headers, poller.flagTimeout)
}

func (poller *FeatureFlagsPoller) request(method string, reqUrl string, requestData []byte, headers http.Header, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(poller.ctx, timeout)

	req, err := http.NewRequestWithContext(ctx, method, reqUrl, bytes.NewReader(requestData))
	if err != nil {
		poller.Logger.Errorf("creating request - %s", err)
		cancel()
		return nil, nil, err
	}

	version := getVersion()

	req.Header.Add("User-Agent", SDKName+"/"+version)
	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Content-Length", fmt.Sprintf("%d", len(requestData)))

	for key, val := range headers {
		req.Header[key] = val
	}

	res, err := poller.http.Do(req)
	if err != nil {
		poller.Logger.Errorf("sending request - %s", err)
	}

	return res, cancel, err
}

// ForceReload requests an immediate reload of local feature flag definitions.
// It does nothing once the poller has shut down. The send selects on shutdown
// so a reload racing Close cannot send on a closed channel.
func (poller *FeatureFlagsPoller) ForceReload() {
	select {
	case <-poller.shutdown:
	case poller.forceReload <- reloadRequest{}:
	}
}

// setPaused pauses or resumes scheduled polls. Resuming after a skipped poll
// reloads definitions on the polling goroutine without blocking the caller.
func (poller *FeatureFlagsPoller) setPaused(paused bool) {
	poller.paused.Store(paused)
	if paused {
		return
	}
	select {
	case poller.resume <- struct{}{}:
	default:
	}
}

// reloadRequest asks the polling goroutine for a reload. When done is set, the
// goroutine sends the reload's outcome on it; done must be buffered.
type reloadRequest struct {
	done chan<- error
}

func (r reloadRequest) finish(err error) {
	if r.done != nil {
		r.done <- err
	}
}

// reloadAndWait runs a reload on the polling goroutine and waits for its outcome.
// If ctx ends first it returns ctx.Err() and the reload still completes.
func (poller *FeatureFlagsPoller) reloadAndWait(ctx context.Context) error {
	done := make(chan error, 1)
	select {
	case <-poller.shutdown:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case poller.forceReload <- reloadRequest{done: done}:
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// beginShutdown stops new fetches and provider calls other than Shutdown before
// shutdownPoller runs.
func (poller *FeatureFlagsPoller) beginShutdown() {
	poller.closing.Store(true)
}

// shutdownPoller stops the polling goroutine, which releases the cache provider on
// its way out so that Shutdown never overlaps another provider call. Once ctx is
// done, in-flight polling work is cancelled without extending the caller's wait.
// The goroutine releases the provider after its active operation returns.
func (poller *FeatureFlagsPoller) shutdownPoller(ctx context.Context) {
	poller.shutdownCtx = ctx
	close(poller.shutdown)
	poller.startOnce.Do(func() {
		close(poller.firstFeatureFlagRequestFinished)
		go func() {
			defer close(poller.shutdownDone)
			poller.shutdownCacheProvider(ctx)
		}()
	})

	select {
	case <-poller.shutdownDone:
	case <-ctx.Done():
		poller.Logger.Warnf("[FEATURE FLAGS] Polling did not stop before the shutdown deadline, cancelling: %s", ctx.Err())
		poller.cancel()
	}
}

// getFeatureFlagVariants is a helper function to get the feature flag variants for
// a given distinctId, groups, personProperties, and groupProperties.
// This makes a request to the flags endpoint and returns the response.
// This is used in fallback scenarios where we can't compute the flag locally.
func (poller *FeatureFlagsPoller) getFeatureFlagVariants(distinctId string, deviceId *string, groups Groups, personProperties Properties, groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys) (*FlagsResponse, error) {
	return poller.decider.makeFlagsRequest(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent, poller.disableGeoIP, nil)
}

// getFeatureFlagVariantsWithFallback evaluates all feature flags for capture enrichment,
// preferring local evaluation and only contacting the remote /flags endpoint to fill in
// flags that cannot be computed locally (or when no local definitions are loaded).
//
// When onlyEvaluateLocally is true it stays strictly local: flags that cannot be evaluated
// locally are simply omitted and no remote request is made, blocking on the initial
// definitions fetch since it has no remote path to fall back to. The default path never
// blocks on that fetch: if definitions aren't loaded yet it treats this as "no definitions"
// and goes straight to the remote /flags fallback, so the first capture isn't stalled.
//
// The returned map includes flags that resolved to false; the caller attaches a
// $feature/<key> property for each entry and excludes false-valued flags from
// $active_feature_flags, matching the other SDKs.
func (poller *FeatureFlagsPoller) getFeatureFlagVariantsWithFallback(distinctId string, deviceId *string, groups Groups, personProperties Properties, groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys, onlyEvaluateLocally bool) (map[string]interface{}, error) {
	var state *flagsState
	if onlyEvaluateLocally {
		var err error
		state, err = poller.getLoadedState()
		if err != nil {
			return nil, err
		}
	} else {
		// Capture's default path must not block on the initial definitions request.
		poller.retryFailedLoad()
		state = poller.getState()
	}
	var flags []FeatureFlag
	var cohorts map[string]PropertyGroup
	if state != nil {
		flags, cohorts = state.featureFlags, state.cohorts
	}
	result := make(map[string]interface{}, len(flags))

	// Fall back to the remote request when no definitions are loaded or any flag
	// can't be computed locally.
	fallbackToDecide := len(flags) == 0
	for _, flag := range flags {
		flagValue, computeErr := poller.computeFlagLocally(
			flag,
			distinctId,
			deviceId,
			groups,
			personProperties,
			groupProperties,
			knownAbsent,
			cohorts,
			state,
		)
		if computeErr != nil {
			// Any flag we can't evaluate locally — experience continuity, missing
			// properties, a static cohort, or missing group context — is deferred
			// to the remote /flags request, which is authoritative. This mirrors
			// GetAllFlags and the single-flag fallback. Under OnlyEvaluateLocally
			// there is no remote call, so such flags are simply omitted.
			fallbackToDecide = true
			continue
		}
		result[flag.Key] = flagValue
	}

	if fallbackToDecide && !onlyEvaluateLocally {
		flagsResponse, remoteErr := poller.getFeatureFlagVariants(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent)
		if remoteErr != nil {
			return nil, remoteErr
		}
		copyEvaluatedFlagValues(result, flagsResponse)
	}

	return result, nil
}

func (poller *FeatureFlagsPoller) getFeatureFlagVariant(key string, distinctId string, deviceId *string, groups Groups, personProperties Properties, groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys) (interface{}, error) {
	var result interface{} = false

	flagsResponse, variantErr := poller.getFeatureFlagVariants(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent)

	if variantErr != nil {
		return false, variantErr
	}

	if remoteFlagFailed(flagsResponse, key) {
		return nil, errFlagEvaluationFailed(key)
	}

	for flagKey, flagValue := range flagsResponse.FeatureFlags {
		if key == flagKey {
			return flagValue, nil
		}
	}
	return result, nil
}

func (poller *FeatureFlagsPoller) getFeatureFlagPayload(key string, distinctId string, deviceId *string, groups Groups, personProperties Properties, groupProperties map[string]Properties, knownAbsent *knownAbsentPropertyKeys) (string, error) {
	flagsResponse, err := poller.getFeatureFlagVariants(distinctId, deviceId, groups, personProperties, groupProperties, knownAbsent)
	if err != nil {
		return "", err
	}
	if flagsResponse != nil {
		if remoteFlagFailed(flagsResponse, key) {
			return "", errFlagEvaluationFailed(key)
		}
		if payload, ok := flagsResponse.FeatureFlagPayloads[key]; ok {
			decoded, payloadErr := decodePayload(payload)
			if payloadErr != nil && poller.Logger != nil {
				poller.Logger.Warnf("[FEATURE FLAGS] Ignoring payload for flag %s - %s", key, payloadErr)
			}
			return decoded, nil
		}
	}
	return "", nil
}

func getSafeProp[T any](properties map[string]any, key string) T {
	switch v := properties[key].(type) {
	case T:
		return v
	default:
		var defaultValue T
		return defaultValue
	}
}

// evaluationState preserves legacy defaults for context-free helper callers.
// Production evaluation passes the snapshot selected with the flag and never reloads it.
func (poller *FeatureFlagsPoller) evaluationState(snapshots []*flagsState) *flagsState {
	if len(snapshots) > 0 && snapshots[0] != nil {
		return snapshots[0]
	}
	return &flagsState{flagsByKey: poller.getFlagsByKey(), groups: poller.getGroups()}
}
