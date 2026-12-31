package posthog

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Semantic versions the way the flags service reads them, which uses Rust's semver crate:
// a pre-release sorts below its release, build metadata takes part in the ordering, and a
// range matches a pre-release only when it names a pre-release of the same version.

const (
	semverPreRelease = `(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*`
	semverBuild      = `[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*`
)

var (
	semverVersionRegex  = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?(?:-(` + semverPreRelease + `))?(?:\+(` + semverBuild + `))?$`)
	semverWildcardRegex = regexp.MustCompile(`^([0-9]+)(?:(?:\.[xX*]){1,2}|\.([0-9]+)\.[xX*])$`)
	// A semver_wildcard value without a wildcard. Only a full version can have a suffix.
	semverBareRegex = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$|^[0-9]+\.[0-9]+\.(?:0|[1-9][0-9]*)(?:[-+].*)?$`)
)

type semverVersion struct {
	major, minor, patch uint64
	pre, build          string
}

// semverFilter is the value of a semver_* filter. parts counts the numbers a range names:
// 1.* names one and * none.
type semverFilter struct {
	operator string
	version  semverVersion
	parts    int
}

func isSemverOperator(operator string) bool {
	switch operator {
	case "semver_eq", "semver_neq", "semver_gt", "semver_gte", "semver_lt", "semver_lte", "semver_tilde", "semver_caret", "semver_wildcard":
		return true
	}
	return false
}

// trimSemver drops one leading "v" before the outer whitespace, so " v1.2.3" is not a version.
func trimSemver(text string) string {
	return strings.TrimSpace(strings.TrimPrefix(text, "v"))
}

// parseSemver reads a version. A missing minor or patch number is zero and leading zeros
// of the three numbers are ignored.
func parseSemver(text string) (version semverVersion, ok bool) {
	match := semverVersionRegex.FindStringSubmatch(trimSemver(text))
	if match == nil {
		return semverVersion{}, false
	}
	version.pre, version.build = match[4], match[5]
	return version, parseSemverNumbers(match[1:4], &version.major, &version.minor, &version.patch)
}

// parseSemverNumbers reports false when a number does not fit in 64 bits.
func parseSemverNumbers(texts []string, numbers ...*uint64) bool {
	for i, text := range texts {
		if text == "" {
			continue
		}
		number, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return false
		}
		*numbers[i] = number
	}
	return true
}

// parseSemverFilter reads the value of a semver_* filter, or returns an
// unsupported_definition error when the operator cannot use it.
func parseSemverFilter(operator string, value interface{}) (semverFilter, *InconclusiveMatchError) {
	if operator == "semver_wildcard" && value == float64(0) {
		// 0 is ^0 and 0.0 is ^0.0. Any other number is the same range in both forms.
		return semverFilter{}, errAmbiguousExactNumber
	}
	text := exactValueToString(value)
	filter, ok := semverFilter{operator: operator, parts: 3}, false
	if operator != "semver_wildcard" {
		filter.version, ok = parseSemver(text)
	}
	if !ok && (operator == "semver_wildcard" || operator == "semver_tilde" || operator == "semver_caret") {
		filter, ok = parseSemverRange(operator, trimSemver(text))
	}
	if !ok {
		return semverFilter{}, &InconclusiveMatchError{msg: fmt.Sprintf("flag semver value %q is not valid for operator %s", text, operator), Reason: UnresolvedFlagReasonUnsupportedDefinition}
	}
	return filter, nil
}

// parseSemverRange reads a range with a wildcard, or any semver_wildcard value.
func parseSemverRange(operator, text string) (filter semverFilter, ok bool) {
	filter.operator = operator
	parts := strings.Split(text, ".")
	// Tilde and caret take a wildcard only in a value with all three numbers.
	if match := semverWildcardRegex.FindStringSubmatch(text); match != nil && (operator == "semver_wildcard" || len(parts) == 3) {
		filter.parts = 1
		if match[2] != "" {
			filter.parts = 2
		}
		return filter, parseSemverNumbers(match[1:], &filter.version.major, &filter.version.minor)
	}
	if operator != "semver_wildcard" {
		return semverFilter{}, false
	}
	if text == "*" || text == "x" || text == "X" {
		return filter, true
	}

	// The flags service reads a value without a wildcard as a caret range. It normalizes
	// this one differently: leading zeros go from every part, and "*" becomes "x".
	for i, part := range parts {
		if number, err := strconv.ParseUint(part, 10, 64); err == nil {
			parts[i] = strconv.FormatUint(number, 10)
		}
	}
	text = strings.ReplaceAll(strings.Join(parts, "."), "*", "x")
	if !semverBareRegex.MatchString(text) {
		return semverFilter{}, false
	}
	filter.operator, filter.parts = "semver_caret", min(len(parts), 3)
	filter.version, ok = parseSemver(text)
	return filter, ok
}

func (f semverFilter) matches(version semverVersion) bool {
	switch f.operator {
	case "semver_tilde", "semver_caret", "semver_wildcard":
		return f.inRange(version)
	}
	order := version.compare(f.version)
	switch f.operator {
	case "semver_eq":
		return order == 0
	case "semver_neq":
		return order != 0
	case "semver_gt":
		return order > 0
	case "semver_gte":
		return order >= 0
	case "semver_lt":
		return order < 0
	case "semver_lte":
		return order <= 0
	}
	return false
}

func (f semverFilter) inRange(version semverVersion) bool {
	sameMajor := version.major == f.version.major
	sameMinor := sameMajor && version.minor == f.version.minor
	samePatch := sameMinor && version.patch == f.version.patch
	if version.pre != "" && (f.version.pre == "" || !samePatch) {
		return false
	}
	if f.operator == "semver_wildcard" {
		return f.parts == 0 || f.parts == 1 && sameMajor || sameMinor
	}
	// Ranges ignore build metadata.
	version.build, f.version.build = "", ""
	if version.compare(f.version) < 0 {
		return false
	}
	if f.operator == "semver_tilde" {
		return f.parts == 1 && sameMajor || sameMinor
	}
	// A caret range keeps the numbers up to the first one that is not zero.
	switch {
	case f.version.major > 0 || f.parts == 1:
		return sameMajor
	case f.version.minor > 0 || f.parts == 2:
		return sameMinor
	default:
		return samePatch
	}
}

func (v semverVersion) compare(other semverVersion) int {
	order := cmp.Or(cmp.Compare(v.major, other.major), cmp.Compare(v.minor, other.minor), cmp.Compare(v.patch, other.patch))
	if order != 0 {
		return order
	}
	if v.pre != other.pre {
		// A release is above each of its pre-releases.
		if v.pre == "" {
			return 1
		}
		if other.pre == "" {
			return -1
		}
		return compareSemverIdentifiers(v.pre, other.pre)
	}
	if v.build == other.build {
		return 0
	}
	return compareSemverIdentifiers(v.build, other.build)
}

// compareSemverIdentifiers orders dot-separated identifiers. Numeric ones compare as
// numbers and are below the others.
func compareSemverIdentifiers(a, b string) int {
	aParts, bParts := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		aPart, bPart := aParts[i], bParts[i]
		aNumeric, bNumeric := strings.Trim(aPart, "0123456789") == "", strings.Trim(bPart, "0123456789") == ""
		var order int
		switch {
		case aNumeric && bNumeric:
			aDigits, bDigits := strings.TrimLeft(aPart, "0"), strings.TrimLeft(bPart, "0")
			order = cmp.Or(cmp.Compare(len(aDigits), len(bDigits)), cmp.Compare(aDigits, bDigits), cmp.Compare(len(aPart), len(bPart)))
		case aNumeric:
			order = -1
		case bNumeric:
			order = 1
		default:
			order = cmp.Compare(aPart, bPart)
		}
		if order != 0 {
			return order
		}
	}
	return cmp.Compare(len(aParts), len(bParts))
}
