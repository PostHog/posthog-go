package posthog

import "log/slog"

// Exception metadata that the SDK's own capture boundaries set, as the
// exception-event-metadata contract in PostHog/sdk-specs defines it.
const (
	propertyExceptionLevel = "$exception_level"

	exceptionLevelError   = "error"
	exceptionLevelWarning = "warning"
	exceptionLevelInfo    = "info"
	exceptionLevelDebug   = "debug"

	exceptionMechanismGeneric    = "generic"
	exceptionMechanismLogger     = "logger"
	exceptionMechanismMiddleware = "middleware"
	exceptionMechanismChained    = "chained"

	exceptionSourceSlog              = "go.slog"
	exceptionSourceHTTPRecoverMiddle = "go.http_recover_middleware"

	// maxExceptionListEntries is the most $exception_list entries an event carries.
	maxExceptionListEntries = 50
)

// boundaryMechanism is the mechanism of the first entry an SDK capture
// boundary creates.
func boundaryMechanism(mechanismType string, handled, synthetic bool) *ExceptionMechanism {
	return &ExceptionMechanism{
		Type:      mechanismType,
		Handled:   Ptr(handled),
		Synthetic: Ptr(synthetic),
	}
}

// slogExceptionLevel maps a slog level to $exception_level. Levels above
// slog.LevelError are custom, so they stay "error" rather than become "fatal".
func slogExceptionLevel(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return exceptionLevelError
	case level >= slog.LevelWarn:
		return exceptionLevelWarning
	case level >= slog.LevelInfo:
		return exceptionLevelInfo
	default:
		return exceptionLevelDebug
	}
}

// linkExceptionList returns a copy of items in which every entry has a
// mechanism carrying exception_id, and every entry after the first has a
// parent_id and a type. It never changes items.
//
// The list's own exception_id and parent_id values are kept when they form a
// valid tree: the first entry is 0, the IDs are unique and non-negative, and
// every later entry's parent is an earlier entry. Otherwise the entries are
// numbered by position and read as a chain, outermost first, each later entry
// reached from the one before it. A rebuilt entry keeps its source only when it
// named no parent or named the entry before it, since source describes the edge
// to its parent. Later entries always get the type "chained": the capture
// category belongs to the first entry only. The first entry has no parent, so
// its parent_id and source are dropped.
// A kept tree is sent depth first, children in their list order. At most
// maxExceptionListEntries entries are sent: the first ones in that order, so
// every kept entry's parent is kept too.
func linkExceptionList(items []ExceptionItem) []ExceptionItem {
	if len(items) == 0 {
		return items
	}
	keepLinkage := validExceptionLinkage(items)
	if keepLinkage {
		items = depthFirstExceptionList(items, maxExceptionListEntries)
	}
	if len(items) > maxExceptionListEntries {
		items = items[:maxExceptionListEntries]
	}
	linked := make([]ExceptionItem, len(items))
	for i, item := range items {
		var mechanism ExceptionMechanism
		if item.Mechanism != nil {
			mechanism = *item.Mechanism
		}
		if keepLinkage {
			mechanism.ExceptionId = Ptr(*item.Mechanism.ExceptionId)
		} else {
			mechanism.ExceptionId = Ptr(i)
		}
		if i == 0 {
			mechanism.ParentId = nil
			mechanism.Source = ""
		} else {
			if keepLinkage {
				mechanism.ParentId = Ptr(*item.Mechanism.ParentId)
			} else {
				if !suppliedParentIsPrevious(items, i) {
					mechanism.Source = ""
				}
				mechanism.ParentId = Ptr(i - 1)
			}
			mechanism.Type = exceptionMechanismChained
		}
		item.Mechanism = &mechanism
		linked[i] = item
	}
	return linked
}

// suppliedParentIsPrevious reports whether items[i] named no parent, or named
// the entry before it, so its source still describes the edge a rebuilt chain
// gives it.
func suppliedParentIsPrevious(items []ExceptionItem, i int) bool {
	mechanism := items[i].Mechanism
	if mechanism == nil || mechanism.ParentId == nil {
		return true
	}
	previous := items[i-1].Mechanism
	return previous != nil && previous.ExceptionId != nil &&
		*previous.ExceptionId == *mechanism.ParentId
}

// depthFirstExceptionList returns the first limit entries of a list that
// validExceptionLinkage accepted, ordered depth first from its first entry with
// siblings in list order. Every entry is reachable, since each parent comes
// earlier in the list.
func depthFirstExceptionList(items []ExceptionItem, limit int) []ExceptionItem {
	children := make(map[int][]int, len(items))
	for i := 1; i < len(items); i++ {
		parent := *items[i].Mechanism.ParentId
		children[parent] = append(children[parent], i)
	}
	ordered := make([]ExceptionItem, 0, min(len(items), limit))
	stack := []int{0}
	for len(stack) > 0 && len(ordered) < limit {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		ordered = append(ordered, items[i])
		next := children[*items[i].Mechanism.ExceptionId]
		for j := len(next) - 1; j >= 0; j-- {
			stack = append(stack, next[j])
		}
	}
	return ordered
}

func validExceptionLinkage(items []ExceptionItem) bool {
	seen := make(map[int]bool, len(items))
	for i, item := range items {
		mechanism := item.Mechanism
		if mechanism == nil || mechanism.ExceptionId == nil {
			return false
		}
		id := *mechanism.ExceptionId
		if id < 0 || seen[id] || (i == 0 && id != 0) {
			return false
		}
		if i > 0 && (mechanism.ParentId == nil || !seen[*mechanism.ParentId]) {
			return false
		}
		seen[id] = true
	}
	return true
}
