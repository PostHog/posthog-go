package posthog

import (
	"errors"
	"strconv"
	"time"

	json "github.com/goccy/go-json"
)

var errDateInDSTGap = errors.New("date falls in a timezone transition that skips it")

// dateContext carries the timezone and clock used to read dates during local
// evaluation. Flags without a known project timezone read dates in UTC.
type dateContext struct {
	location *time.Location
	now      time.Time
}

func (c dateContext) locationOrUTC() *time.Location {
	if c.location != nil {
		return c.location
	}
	return time.UTC
}

func (c dateContext) currentTime() time.Time {
	if !c.now.IsZero() {
		return c.now
	}
	return time.Now()
}

// parseProjectTimezone resolves the top-level timezone of a definitions feed.
// A missing, empty, non-string, or unresolvable value is unknown and reads
// dates in UTC, as before the feed carried the timezone. Binaries running in
// minimal images without system zoneinfo can import _ "time/tzdata" or build
// with -tags timetzdata so IANA names resolve.
func parseProjectTimezone(raw json.RawMessage) *time.Location {
	if len(raw) == 0 {
		return time.UTC
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil || name == "" || name == "Local" {
		return time.UTC
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}

// wallClockInstant returns the instant a naive wall clock names in loc. A wall
// clock repeated by a fall-back transition resolves to its earlier instant, and
// one skipped by a spring-forward transition has no instant.
func wallClockInstant(wall time.Time, loc *time.Location) (time.Time, bool) {
	year, month, day := wall.Date()
	hour, minute, second := wall.Clock()
	nsec := wall.Nanosecond()

	if loc == nil || loc == time.UTC {
		return time.Date(year, month, day, hour, minute, second, nsec, time.UTC), true
	}

	wallUTC := time.Date(year, month, day, hour, minute, second, nsec, time.UTC)
	guess := time.Date(year, month, day, hour, minute, second, nsec, loc)

	var offsets [5]int
	offsetCount := 0
	for _, probe := range [...]time.Time{
		guess.Add(-72 * time.Hour),
		guess.Add(-24 * time.Hour),
		guess,
		guess.Add(24 * time.Hour),
		guess.Add(72 * time.Hour),
	} {
		_, offset := probe.In(loc).Zone()
		duplicate := false
		for i := 0; i < offsetCount; i++ {
			if offsets[i] == offset {
				duplicate = true
				break
			}
		}
		if !duplicate {
			offsets[offsetCount] = offset
			offsetCount++
		}
	}

	var best time.Time
	found := false
	for i := 0; i < offsetCount; i++ {
		candidate := wallUTC.Add(-time.Duration(offsets[i]) * time.Second)
		local := candidate.In(loc)
		gotYear, gotMonth, gotDay := local.Date()
		gotHour, gotMinute, gotSecond := local.Clock()
		if gotYear != year || gotMonth != month || gotDay != day ||
			gotHour != hour || gotMinute != minute || gotSecond != second || local.Nanosecond() != nsec {
			continue
		}
		if !found || candidate.Before(best) {
			best = candidate
			found = true
		}
	}
	if !found {
		return time.Time{}, false
	}
	return best.UTC(), true
}

// parseDateInContext parses an ISO 8601 date or a relative date lookback. Dates
// with an explicit offset keep that offset; date-only and naive date-times are
// read as wall clocks in the effective timezone.
func parseDateInContext(dateStr string, ctx dateContext) (time.Time, error) {
	for _, layout := range [...]string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, dateStr); err == nil {
			return parsed.UTC(), nil
		}
	}

	loc := ctx.locationOrUTC()
	for _, layout := range [...]string{
		time.DateOnly,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
	} {
		wall, err := time.Parse(layout, dateStr)
		if err != nil {
			continue
		}
		instant, ok := wallClockInstant(wall, loc)
		if !ok {
			return time.Time{}, errDateInDSTGap
		}
		return instant, nil
	}

	relative, err := parseRelativeDateInContext(dateStr, ctx)
	if err == nil {
		return relative, nil
	}
	if errors.Is(err, errDateInDSTGap) {
		return time.Time{}, errDateInDSTGap
	}
	return time.Time{}, errors.New("invalid date format, must be ISO 8601 or relative format (e.g., '-7d')")
}

// parseRelativeDateInContext reads a relative lookback such as "-7d" or "1h".
// The lookback is subtracted on the wall clock of the effective timezone, so
// calendar days and hours keep the local time of day across offset changes.
func parseRelativeDateInContext(dateStr string, ctx dateContext) (time.Time, error) {
	matches := relativeDateRegex.FindStringSubmatch(dateStr)
	if matches == nil {
		return time.Time{}, errors.New("invalid relative date format")
	}

	number, err := strconv.Atoi(matches[1])
	if err != nil {
		return time.Time{}, errors.New("invalid number in relative date")
	}
	if number >= 10000 {
		return time.Time{}, errors.New("relative date number too large (must be < 10000)")
	}

	loc := ctx.locationOrUTC()
	now := ctx.currentTime().In(loc)
	year, month, day := now.Date()
	hour, minute, second := now.Clock()
	wall := time.Date(year, month, day, hour, minute, second, now.Nanosecond(), time.UTC)

	switch matches[2] {
	case "h":
		wall = wall.Add(-time.Duration(number) * time.Hour)
	case "d":
		wall = wall.AddDate(0, 0, -number)
	case "w":
		wall = wall.AddDate(0, 0, -number*7)
	case "m":
		wall = subtractMonths(wall, number)
	case "y":
		wall = subtractYears(wall, number)
	default:
		return time.Time{}, errors.New("invalid interval in relative date")
	}

	if wall.Year() < 1 || wall.Year() > 9999 {
		return time.Time{}, errors.New("relative date is outside the supported years")
	}
	instant, ok := wallClockInstant(wall, loc)
	if !ok {
		return time.Time{}, errDateInDSTGap
	}
	return instant, nil
}
