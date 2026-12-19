package posthog

import (
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type exactNamedString string

type exactMarshaledString struct{}

func (exactMarshaledString) MarshalJSON() ([]byte, error) {
	return []byte(`"pro"`), nil
}

func TestMatchPropertyValue(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "Browser",
		Value:    "Chrome",
		Operator: "exact",
	}

	properties := NewProperties().Set("Browser", "Chrome")

	isMatch, err := matchProperty(property, properties)

	if err != nil || !isMatch {
		t.Error("Value is not a match")
	}

}

func TestMatchPropertyPresenceOperators(t *testing.T) {
	values := []struct {
		name  string
		value interface{}
	}{
		{name: "nil", value: nil},
		{name: "false", value: false},
		{name: "zero", value: 0},
		{name: "empty string", value: ""},
		{name: "empty slice", value: []interface{}{}},
		{name: "empty map", value: map[string]interface{}{}},
	}
	operators := []struct {
		name     string
		expected bool
	}{
		{name: "is_set", expected: true},
		{name: "is_not_set", expected: false},
	}

	for _, value := range values {
		t.Run(value.name, func(t *testing.T) {
			properties := NewProperties().Set("key", value.value)
			for _, operator := range operators {
				t.Run(operator.name, func(t *testing.T) {
					isMatch, err := matchProperty(FlagProperty{Type: "person", Key: "key", Operator: operator.name}, properties)
					require.NoError(t, err)
					require.Equal(t, operator.expected, isMatch)
				})
			}
		})
	}

	for _, operator := range operators {
		t.Run("missing/"+operator.name, func(t *testing.T) {
			isMatch, err := matchProperty(FlagProperty{Type: "person", Key: "key", Operator: operator.name}, NewProperties())
			require.False(t, isMatch)
			require.ErrorIs(t, err, errMissingPropertyValue)
			var inconclusiveErr *InconclusiveMatchError
			require.ErrorAs(t, err, &inconclusiveErr)
		})
	}
}

func TestMatchPropertyInvalidOperator(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "Browser",
		Value:    "Chrome",
		Operator: "is_unknown",
	}

	properties := NewProperties().Set("Browser", "Chrome")

	isMatch, err := matchProperty(property, properties)

	if isMatch == true {
		t.Error("Should not match")
	}

	var inconclusiveErr *InconclusiveMatchError
	if !errors.As(err, &inconclusiveErr) {
		t.Error("Error type is not a match")
	}

}

func TestMatchPropertySlice(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "Browser",
		Value:    []interface{}{"Chrome", "Firefox"},
		Operator: "exact",
	}

	for _, tt := range []struct {
		name       string
		properties Properties
		expected   bool
		err        error
	}{
		{
			name:       "match with Chrome",
			properties: NewProperties().Set("Browser", "Chrome"),
			expected:   true,
		},
		{
			name:       "match with Firefox",
			properties: NewProperties().Set("Browser", "Firefox"),
			expected:   true,
		},
		{
			name:       "no match with Explorer",
			properties: NewProperties().Set("Browser", "Explorer"),
		},
		{
			name:       "no match with unknown key",
			properties: NewProperties().Set("Car", "Chrome"),
			err:        errors.New(""),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isMatch, err := matchProperty(property, tt.properties)
			if tt.err != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.expected, isMatch)
		})
	}
}

func TestMatchPropertySliceExact(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "Browser",
		Value:    []interface{}{"Chrome", "Firefox"},
		Operator: "exact",
	}

	isMatch, err := matchProperty(property, NewProperties().Set("Browser", "Chrome"))
	require.NoError(t, err)
	require.True(t, isMatch)

	isMatch, err = matchProperty(property, NewProperties().Set("Browser", "Firefox"))
	require.NoError(t, err)
	require.True(t, isMatch)

	isMatch, err = matchProperty(property, NewProperties().Set("Browser", "Explorer"))
	require.NoError(t, err)
	require.False(t, isMatch)

	isMatch, err = matchProperty(property, NewProperties().Set("Car", "Fiat"))
	require.Error(t, err)
	require.False(t, isMatch)
}

func TestMatchPropertyExactCaseInsensitiveAndCoerced(t *testing.T) {
	// "exact"/"is_not" match case-insensitively and after string coercion, like
	// the icontains/starts_with operators here and the reference SDKs. Plain Go
	// "==" made them case- and type-sensitive, so these used to be wrong.
	exact := func(value, override interface{}) bool {
		m, err := matchProperty(FlagProperty{Type: "person", Key: "k", Value: value, Operator: "exact"}, NewProperties().Set("k", override))
		require.NoError(t, err)
		return m
	}
	require.True(t, exact("US", "us"))
	require.True(t, exact("Value", "value"))
	require.True(t, exact("Ä", "ä"))
	require.True(t, exact("İ", "i\u0307"))
	require.True(t, exact("ΟΣ", "ος"))
	require.True(t, exact(1, "1"))
	require.True(t, exact("1", 1))
	require.False(t, exact("US", "CA"))
	require.False(t, exact("İ", "i"))
	require.False(t, exact("Σ", "ς"))
	require.False(t, exact("ß", "ss"))

	require.True(t, exact([]interface{}{"US", "Ä"}, "ä"))
	require.False(t, exact([]interface{}{"US", "Σ"}, "ς"))

	isNot, err := matchProperty(FlagProperty{Type: "person", Key: "k", Value: "US", Operator: "is_not"}, NewProperties().Set("k", "us"))
	require.NoError(t, err)
	require.False(t, isNot)
	isNot, err = matchProperty(FlagProperty{Type: "person", Key: "k", Value: "Σ", Operator: "is_not"}, NewProperties().Set("k", "ς"))
	require.NoError(t, err)
	require.True(t, isNot)
}

func TestMatchPropertyExactTreatsInvalidUTF8LikeJSONEncoding(t *testing.T) {
	exact := func(value, override interface{}) bool {
		m, err := matchProperty(FlagProperty{Type: "person", Key: "k", Value: value, Operator: "exact"}, NewProperties().Set("k", override))
		require.NoError(t, err)
		return m
	}
	require.True(t, exact("a\ufffd\ufffdb", "A\xff\xfeB"))
	require.False(t, exact("a\ufffdb", "A\xff\xfeB"))
	require.True(t, exact([]interface{}{"x", "\ufffdσ\ufffd"}, "\xc3Σ\xcc"))
	require.Equal(t, "\ufffd\ufffd\u0301\ufffd\ufffd\ufffd\ufffd\ufffd", unicodeLower("\xff\xcc\xcc\x81\xe0\xa4\xed\xa0\x80"))
}

func TestMatchPropertyExactUsesBackendBooleanPrecedence(t *testing.T) {
	tests := []struct {
		name     string
		filter   interface{}
		actual   interface{}
		expected bool
	}{
		{name: "false matches arbitrary falsey string", filter: false, actual: "banana", expected: true},
		{name: "false string matches zero", filter: "false", actual: 0, expected: true},
		{name: "boolean parsing uses lowercase not case folding", filter: "falſe", actual: false, expected: false},
		{name: "false array matches null", filter: []interface{}{"false"}, actual: nil, expected: true},
		{name: "mixed boolean array is aggregate false", filter: []interface{}{"true", "false"}, actual: "pro", expected: true},
		{name: "mixed boolean array does not use any", filter: []interface{}{"true", "false"}, actual: "true", expected: false},
		{name: "empty array is aggregate true for boolean", filter: []interface{}{}, actual: true, expected: true},
		{name: "empty array is aggregate true for string", filter: []interface{}{}, actual: "TRUE", expected: true},
		{name: "empty array is aggregate true for empty array", filter: []interface{}{}, actual: []interface{}{}, expected: true},
		{name: "empty array is aggregate true for true array", filter: []interface{}{}, actual: []interface{}{true}, expected: true},
		{name: "typed boolean array uses aggregate truthiness", filter: true, actual: []bool{true}, expected: true},
		{name: "ordinary arrays still use any", filter: []interface{}{"FREE", "PRO"}, actual: "pro", expected: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exact, err := matchProperty(
				FlagProperty{Type: "person", Key: "k", Value: test.filter, Operator: "exact"},
				NewProperties().Set("k", test.actual),
			)
			require.NoError(t, err)
			require.Equal(t, test.expected, exact)

			isNot, err := matchProperty(
				FlagProperty{Type: "person", Key: "k", Value: test.filter, Operator: "is_not"},
				NewProperties().Set("k", test.actual),
			)
			require.NoError(t, err)
			require.Equal(t, !test.expected, isNot)
		})
	}
}

func TestMatchPropertyExactUsesBackendJSONRepresentation(t *testing.T) {
	tests := []struct {
		name   string
		filter string
		actual interface{}
	}{
		{name: "null", filter: "null", actual: nil},
		{name: "array", filter: "[1,2]", actual: []interface{}{1, 2}},
		{name: "typed integer array", filter: "[1,2]", actual: []int{1, 2}},
		{name: "typed large integer map", filter: `{"a":9007199254740993}`, actual: map[string]int64{"a": 9007199254740993}},
		{name: "sorted object", filter: `{"a":2,"b":1}`, actual: map[string]interface{}{"b": 1, "a": 2}},
		{name: "integer", filter: "323", actual: 323},
		{name: "integral float", filter: "323.0", actual: float64(323)},
		{name: "negative zero", filter: "-0.0", actual: math.Copysign(0, -1)},
		{name: "small exponent", filter: "1e-7", actual: 1e-7},
		{name: "large exponent", filter: "1e+16", actual: 1e16},
		{name: "fixed small decimal", filter: "0.00001", actual: 1e-5},
		{name: "fixed decimal", filter: "0.000099", actual: 9.9e-5},
		{name: "nested values", filter: `[{"a":1},1e-7]`, actual: []interface{}{map[string]interface{}{"a": 1}, 1e-7}},
		{name: "unescaped HTML characters", filter: `{"<k>":"<b>&"}`, actual: map[string]interface{}{"<k>": "<b>&"}},
		{name: "unescaped line separators", filter: "[\"\u2028\u2029\"]", actual: []interface{}{"\u2028\u2029"}},
		{name: "escaped control characters", filter: `["\b\f\n\r\t\u001f\"\\/"]`, actual: []interface{}{"\b\f\n\r\t\x1f\"\\/"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			matched, err := matchProperty(
				FlagProperty{Type: "person", Key: "k", Value: test.filter, Operator: "exact"},
				NewProperties().Set("k", test.actual),
			)
			require.NoError(t, err)
			require.True(t, matched)
		})
	}
}

// go-json's MarshalNoEscape let the GC see stale stack pointers here, crashing
// with "found bad pointer in Go heap" only under concurrent GC. It reliably
// catches a regression only under -race (or GOGC=1).
func TestMatchPropertyExactNestedValuesConcurrentlyWithGC(t *testing.T) {
	stop := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer func() {
		close(stop)
		<-gcDone
	}()

	var wg sync.WaitGroup
	for worker := 0; worker < 64; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				tier := "<plan>-" + strconv.Itoa(worker*1000+i)
				matched, err := matchProperty(
					FlagProperty{Type: "person", Key: "k", Value: []interface{}{map[string]interface{}{"tier": tier}}, Operator: "exact"},
					NewProperties().Set("k", map[string]interface{}{"tier": tier}),
				)
				if err != nil || !matched {
					t.Errorf("worker %d iteration %d: matched=%v err=%v", worker, i, matched, err)
					return
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestMatchPropertyExactFallsBackForAmbiguousFilterNumbers(t *testing.T) {
	for _, filter := range []interface{}{
		float64(323),
		[]interface{}{float64(323)},
		map[string]interface{}{"a": float64(1)},
		[]interface{}{map[string]interface{}{"a": float64(1)}},
	} {
		matched, err := matchProperty(
			FlagProperty{Type: "person", Key: "k", Value: filter, Operator: "exact"},
			NewProperties().Set("k", "323"),
		)
		require.False(t, matched)
		var inconclusiveErr *InconclusiveMatchError
		require.ErrorAs(t, err, &inconclusiveErr)
	}

	matched, err := matchProperty(
		FlagProperty{Type: "person", Key: "k", Value: "323", Operator: "exact"},
		NewProperties().Set("k", float64(323)),
	)
	require.NoError(t, err)
	require.False(t, matched, "a runtime float retains its .0 when the filter spelling is known")
}

func TestMatchPropertyExactNormalizesNamedAndMarshaledStrings(t *testing.T) {
	for _, actual := range []interface{}{exactNamedString("pro"), exactMarshaledString{}} {
		matched, err := matchProperty(
			FlagProperty{Type: "person", Key: "k", Value: "pro", Operator: "exact"},
			NewProperties().Set("k", actual),
		)
		require.NoError(t, err)
		require.True(t, matched)
	}
}

func TestMatchPropertyStringOperatorsUseASCIICaseFolding(t *testing.T) {
	tests := []struct {
		operator string
		filter   string
		actual   string
		expected bool
	}{
		{operator: "icontains", filter: "VALUE", actual: "a-value-b", expected: true},
		{operator: "not_icontains", filter: "VALUE", actual: "a-value-b", expected: false},
		{operator: "starts_with", filter: "VALUE", actual: "value-b", expected: true},
		{operator: "not_starts_with", filter: "VALUE", actual: "value-b", expected: false},
		{operator: "ends_with", filter: "VALUE", actual: "a-value", expected: true},
		{operator: "not_ends_with", filter: "VALUE", actual: "a-value", expected: false},
		{operator: "icontains", filter: "ä", actual: "Ä", expected: false},
		{operator: "not_icontains", filter: "ä", actual: "Ä", expected: true},
		{operator: "starts_with", filter: "ä", actual: "Äbc", expected: false},
		{operator: "not_starts_with", filter: "ä", actual: "Äbc", expected: true},
		{operator: "ends_with", filter: "ä", actual: "bcÄ", expected: false},
		{operator: "not_ends_with", filter: "ä", actual: "bcÄ", expected: true},
	}

	for _, test := range tests {
		t.Run(test.operator+"/"+test.filter, func(t *testing.T) {
			matched, err := matchProperty(
				FlagProperty{Type: "person", Key: "k", Value: test.filter, Operator: test.operator},
				NewProperties().Set("k", test.actual),
			)
			require.NoError(t, err)
			require.Equal(t, test.expected, matched)
		})
	}
}

func TestMatchPropertyNumberStoredAsString(t *testing.T) {
	// The flags API stores these operands as strings, so local evaluation has to read that
	// form or it falls back to the API for a flag it could have matched itself.
	for _, test := range []struct {
		name     string
		value    interface{}
		operator string
		override interface{}
		expected bool
	}{
		{"gt matches", "5", "gt", 7, true},
		{"gt does not match", "5", "gt", 3, false},
		{"gte matches on equal", "5", "gte", 5, true},
		{"lt matches", "5", "lt", 4, true},
		{"lte matches on equal", "5", "lte", 5, true},
		{"decimal operand", "1.5", "gt", 2, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "Number", Value: test.value, Operator: test.operator}
			matched, err := matchProperty(property, NewProperties().Set("Number", test.override))
			require.NoError(t, err)
			require.Equal(t, test.expected, matched)
		})
	}
}

func TestMatchPropertyOrderableUintAndJSONNumber(t *testing.T) {
	// uint and json.Number are numbers everywhere else in the SDK, so a comparison against
	// one of them has to be evaluated locally instead of failing as not orderable.
	for _, test := range []struct {
		name     string
		value    interface{}
		operator string
		override interface{}
		expected bool
	}{
		{"uint person property", 18, "gt", uint(30), true},
		{"uint operand", uint(18), "lte", 17, true},
		{"json.Number person property", 18, "gte", json.Number("18"), true},
		{"json.Number operand", json.Number("18.5"), "lt", 18, true},
		{"json.Number does not match", json.Number("18"), "gt", 3, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "Number", Value: test.value, Operator: test.operator}
			matched, err := matchProperty(property, NewProperties().Set("Number", test.override))
			require.NoError(t, err)
			require.Equal(t, test.expected, matched)
		})
	}
}

func TestMatchPropertyNonNumericJSONNumberIsNotOrderable(t *testing.T) {
	for _, value := range []json.Number{"not-a-number", "NaN", "Inf"} {
		t.Run(string(value), func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "Number", Value: value, Operator: "gt"}
			_, err := matchProperty(property, NewProperties().Set("Number", 7))
			require.Error(t, err)
		})
	}
}

func TestMatchPropertyNonNumericStringIsNotOrderable(t *testing.T) {
	// ParseFloat accepts "NaN" and "Inf", and a NaN comparison is false whichever way it is
	// asked, so accepting one would answer the condition instead of falling back.
	for _, value := range []string{"not-a-number", "NaN", "Inf", "-Inf"} {
		t.Run(value, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "Number", Value: value, Operator: "gt"}
			_, err := matchProperty(property, NewProperties().Set("Number", 7))
			require.Error(t, err)
		})
	}
}

func TestMatchPropertyGoOnlyNumberSpellingsAreNotOrderable(t *testing.T) {
	// ParseFloat reads "1_0" as 10 and "0x1p3" as 8, but no other SDK or the flags service treats
	// those strings as numbers. They must fall back like any other non-numeric string, not
	// answer the comparison with a value the user never sent.
	for _, spelling := range []string{"1_0", "1_000", "0x1p3", "0X1P3", "0x1.8p1"} {
		for _, side := range []string{"property", "condition"} {
			t.Run(side+"/"+spelling, func(t *testing.T) {
				property := FlagProperty{Type: "person", Key: "Number", Value: "5", Operator: "gt"}
				overrides := NewProperties().Set("Number", spelling)
				if side == "condition" {
					property.Value = spelling
					overrides = NewProperties().Set("Number", 7)
				}
				_, err := matchProperty(property, overrides)
				require.Error(t, err)
			})
		}
	}
}

func TestMatchPropertyNumber(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "Number",
		Value:    5,
		Operator: "gt",
	}

	properties := NewProperties().Set("Number", 7)

	isMatch, err := matchProperty(property, properties)

	if err != nil {
		t.Error(err)
	}

	if !isMatch {
		t.Error("Value is not a match")
	}

	property = FlagProperty{
		Type:     "person",
		Key:      "Number",
		Value:    5,
		Operator: "lt",
	}

	properties = NewProperties().Set("Number", 4)

	isMatch, err = matchProperty(property, properties)

	if err != nil {
		t.Error(err)
	}

	if !isMatch {
		t.Error("Value is not a match")
	}

	property = FlagProperty{
		Type:     "person",
		Key:      "Number",
		Value:    5,
		Operator: "gte",
	}

	properties = NewProperties().Set("Number", 5)

	isMatch, err = matchProperty(property, properties)

	if err != nil {
		t.Error(err)
	}

	if !isMatch {
		t.Error("Value is not a match")
	}

	property = FlagProperty{
		Type:     "person",
		Key:      "Number",
		Value:    5,
		Operator: "lte",
	}

	properties = NewProperties().Set("Number", 4)

	isMatch, err = matchProperty(property, properties)

	if err != nil {
		t.Error(err)
	}

	if !isMatch {
		t.Error("Value is not a match")
	}
}

func TestMatchPropertyStringOperatorsExplicitNull(t *testing.T) {
	tests := []struct {
		operator string
		pattern  string
		expected bool
	}{
		{"icontains", "NUL", true},
		{"icontains", "x", false},
		{"icontains", "<nil>", false},
		{"icontains", "", true},
		{"not_icontains", "NUL", false},
		{"not_icontains", "x", true},
		{"not_icontains", "<nil>", true},
		{"not_icontains", "", false},
		{"starts_with", "NU", true},
		{"starts_with", "x", false},
		{"starts_with", "<", false},
		{"starts_with", "", true},
		{"not_starts_with", "NU", false},
		{"not_starts_with", "x", true},
		{"not_starts_with", "<", true},
		{"not_starts_with", "", false},
		{"ends_with", "LL", true},
		{"ends_with", "x", false},
		{"ends_with", ">", false},
		{"ends_with", "", true},
		{"not_ends_with", "LL", false},
		{"not_ends_with", "x", true},
		{"not_ends_with", ">", true},
		{"not_ends_with", "", false},
		{"regex", "^null$", true},
		{"regex", "ul", true},
		{"regex", "x", false},
		{"regex", "^<nil>$", false},
		{"regex", "^NULL$", false},
		{"regex", "", true},
		{"regex", "[", false},
		{"not_regex", "^null$", false},
		{"not_regex", "ul", false},
		{"not_regex", "x", true},
		{"not_regex", "^<nil>$", true},
		{"not_regex", "^NULL$", true},
		{"not_regex", "", false},
		{"not_regex", "[", false},
	}
	for _, tt := range tests {
		t.Run(tt.operator+"/"+tt.pattern, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "key", Operator: tt.operator, Value: tt.pattern}
			matched, err := matchProperty(property, Properties{"key": nil})
			require.NoError(t, err)
			require.Equal(t, tt.expected, matched)

			t.Run("missing", func(t *testing.T) {
				matched, err := matchProperty(property, Properties{})
				require.False(t, matched)
				require.ErrorIs(t, err, errMissingPropertyValue)
				var inconclusiveErr *InconclusiveMatchError
				require.ErrorAs(t, err, &inconclusiveErr)
			})
		})
	}
}

func TestMatchPropertyRegex(t *testing.T) {

	shouldMatch := []interface{}{"value.com", "value2.com"}

	property := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "\\.com$",
		Operator: "regex",
	}

	for _, val := range shouldMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if !isMatch {
			t.Error("Value is not a match")
		}
	}

	shouldNotMatch := []interface{}{".com343tfvalue5", "Alakazam", 123}

	for _, val := range shouldNotMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if isMatch {
			t.Error("Value is not a match")
		}
	}

	// invalid regex
	property = FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "?*",
		Operator: "regex",
	}

	shouldNotMatch = []interface{}{"value", "valu2"}
	for _, val := range shouldNotMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if isMatch {
			t.Error("Value is not a match")
		}
	}

	// non string value

	property = FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    4,
		Operator: "regex",
	}

	shouldMatch = []interface{}{"4", 4}
	for _, val := range shouldMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if !isMatch {
			t.Error("Value is not a match")
		}
	}
}

func TestMatchPropertyNotRegexHandlesAllValueTypes(t *testing.T) {
	// not_regex must coerce like regex does. JSON numbers arrive as float64,
	// which the old manual type switch rejected with an error even though
	// regex handled it.
	for _, ov := range []interface{}{"123", 123, 123.0, float64(123)} {
		m, err := matchProperty(FlagProperty{Type: "person", Key: "k", Value: "^1", Operator: "not_regex"}, NewProperties().Set("k", ov))
		require.NoError(t, err)
		require.False(t, m) // "123" matches ^1, so not_regex is false
	}
	m, err := matchProperty(FlagProperty{Type: "person", Key: "k", Value: "^9", Operator: "not_regex"}, NewProperties().Set("k", 123.0))
	require.NoError(t, err)
	require.True(t, m) // "123" does not match ^9

	// The feature flags evaluation service stringifies a null property as "null"
	// before matching it. not_regex must negate the regex result as usual.
	m, err = matchProperty(FlagProperty{Type: "person", Key: "k", Value: "^1", Operator: "not_regex"}, NewProperties().Set("k", nil))
	require.NoError(t, err)
	require.True(t, m)
	m, err = matchProperty(FlagProperty{Type: "person", Key: "k", Value: "^null$", Operator: "not_regex"}, NewProperties().Set("k", nil))
	require.NoError(t, err)
	require.False(t, m)
	// Regression guard: Go's default "<nil>" representation must not leak into
	// local evaluation.
	m, err = matchProperty(FlagProperty{Type: "person", Key: "k", Value: "^<nil>$", Operator: "not_regex"}, NewProperties().Set("k", nil))
	require.NoError(t, err)
	require.True(t, m)
}

func TestMatchPropertyContains(t *testing.T) {
	shouldMatch := []interface{}{"value", "value2", "value3", "value4", "343tfvalue5"}

	property := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "valUe",
		Operator: "icontains",
	}

	for _, val := range shouldMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if !isMatch {
			t.Error("Value is not a match")
		}
	}

	shouldNotMatch := []interface{}{"Alakazam", 123}

	for _, val := range shouldNotMatch {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		if err != nil {
			t.Error(err)
		}

		if isMatch {
			t.Error("Value is not a match")
		}
	}
}

func TestMatchPropertyStartsWith(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "Val",
		Operator: "starts_with",
	}

	for _, val := range []interface{}{"value", "VALUE", "vaLue4"} {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	for _, val := range []interface{}{"prevalue", "Alakazam", 123} {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	// Numeric property values are stringified before matching.
	numericProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "3",
		Operator: "starts_with",
	}

	isMatch, err := matchProperty(numericProperty, NewProperties().Set("key", 323))
	require.NoError(t, err)
	require.True(t, isMatch)

	isMatch, err = matchProperty(numericProperty, NewProperties().Set("key", 123))
	require.NoError(t, err)
	require.False(t, isMatch)

	negatedProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "Val",
		Operator: "not_starts_with",
	}

	for _, val := range []interface{}{"value", "VALUE"} {
		isMatch, err := matchProperty(negatedProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	for _, val := range []interface{}{"prevalue", "Alakazam"} {
		isMatch, err := matchProperty(negatedProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	// The negated operator is the exact inverse across numeric values too.
	negatedNumericProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "3",
		Operator: "not_starts_with",
	}

	isMatch, err = matchProperty(negatedNumericProperty, NewProperties().Set("key", 323))
	require.NoError(t, err)
	require.False(t, isMatch)

	isMatch, err = matchProperty(negatedNumericProperty, NewProperties().Set("key", 123))
	require.NoError(t, err)
	require.True(t, isMatch)

	var inconclusiveErr *InconclusiveMatchError
	for _, missing := range []Properties{NewProperties().Set("key2", "value"), NewProperties()} {
		_, err = matchProperty(property, missing)
		require.ErrorAs(t, err, &inconclusiveErr)
	}
}

func TestMatchPropertyEndsWith(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "lUe",
		Operator: "ends_with",
	}

	for _, val := range []interface{}{"value", "VALUE", "343tfvalue"} {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	for _, val := range []interface{}{"value2", "Alakazam", 123} {
		isMatch, err := matchProperty(property, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	// Numeric property values are stringified before matching.
	numericProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "3",
		Operator: "ends_with",
	}

	for _, val := range []interface{}{323, 13, "3"} {
		isMatch, err := matchProperty(numericProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	for _, val := range []interface{}{321, "3val"} {
		isMatch, err := matchProperty(numericProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	negatedProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "lUe",
		Operator: "not_ends_with",
	}

	for _, val := range []interface{}{"value", "VALUE"} {
		isMatch, err := matchProperty(negatedProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	for _, val := range []interface{}{"value2", "Alakazam"} {
		isMatch, err := matchProperty(negatedProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	// The negated operator is the exact inverse across numeric values too.
	negatedNumericProperty := FlagProperty{
		Type:     "person",
		Key:      "key",
		Value:    "3",
		Operator: "not_ends_with",
	}

	for _, val := range []interface{}{323, 13, "3"} {
		isMatch, err := matchProperty(negatedNumericProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.False(t, isMatch, "expected %v not to match", val)
	}

	for _, val := range []interface{}{321, "3val"} {
		isMatch, err := matchProperty(negatedNumericProperty, NewProperties().Set("key", val))
		require.NoError(t, err)
		require.True(t, isMatch, "expected %v to match", val)
	}

	var inconclusiveErr *InconclusiveMatchError
	for _, missing := range []Properties{NewProperties().Set("key2", "value"), NewProperties()} {
		_, err := matchProperty(property, missing)
		require.ErrorAs(t, err, &inconclusiveErr)
	}
}

func TestMatchPropertyDateComparison(t *testing.T) {
	t.Run("RFC3339 dates", func(t *testing.T) {
		// Test is_date_before
		property := FlagProperty{
			Type:     "person",
			Key:      "created_at",
			Value:    "2024-12-31T23:59:59Z",
			Operator: "is_date_before",
		}

		// Should match: 2024-06-15 is before 2024-12-31
		isMatch, err := matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:00:00Z"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 2025-01-01 is after 2024-12-31
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00Z"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test is_date_after
		property.Operator = "is_date_after"

		// Should match: 2025-01-01 is after 2024-12-31
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00Z"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 2024-06-15 is before 2024-12-31
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:00:00Z"))
		require.NoError(t, err)
		require.False(t, isMatch)
	})

	t.Run("ISO 8601 date formats", func(t *testing.T) {
		// Test date-only format (YYYY-MM-DD)
		property := FlagProperty{
			Type:     "person",
			Key:      "created_at",
			Value:    "2024-12-31",
			Operator: "is_date_before",
		}

		// Should match: 2024-06-15 is before 2024-12-31
		isMatch, err := matchProperty(property, NewProperties().Set("created_at", "2024-06-15"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 2025-01-01 is after 2024-12-31
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test datetime without timezone (YYYY-MM-DDTHH:MM:SS)
		property.Value = "2024-12-31T23:59:59"

		// Should match: 2024-06-15T10:00:00 is before 2024-12-31T23:59:59
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:00:00"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 2025-01-01T00:00:00 is after 2024-12-31T23:59:59
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test is_date_after with date-only format
		property.Operator = "is_date_after"
		property.Value = "2024-06-15"

		// Should match: 2025-01-01 is after 2024-06-15
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 2024-01-01 is before 2024-06-15
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-01-01"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test mixing formats (RFC3339 value with date-only property)
		property.Value = "2024-06-15"
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00Z"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Test mixing formats (date-only value with datetime property)
		property.Value = "2024-06-15T12:00:00"
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01"))
		require.NoError(t, err)
		require.True(t, isMatch)
	})

	t.Run("ISO 8601 fractional seconds and timezone offsets", func(t *testing.T) {
		// Test fractional seconds with Z timezone
		property := FlagProperty{
			Type:     "person",
			Key:      "created_at",
			Value:    "2024-12-31T23:59:59.999Z",
			Operator: "is_date_before",
		}

		// Should match: earlier fractional time
		isMatch, err := matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:30:00.123Z"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: later time
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00.001Z"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test timezone offsets (positive)
		property.Value = "2024-06-15T10:00:00+05:30"

		// Should match: earlier time with different timezone
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T03:00:00Z"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: later time
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T12:00:00+05:30"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test timezone offsets (negative)
		property.Value = "2024-06-15T10:00:00-08:00"

		// Should match: earlier time
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T08:00:00-08:00"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Test combined fractional seconds + timezone offset
		property.Value = "2024-12-31T23:59:59.999+01:00"

		// Should match: earlier fractional time with timezone
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-12-31T22:59:59.998+01:00"))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: later time
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2025-01-01T00:00:00.000+01:00"))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test various fractional second precisions
		testCases := []struct {
			name     string
			dateStr  string
			expected bool
		}{
			{"1 digit fractional", "2024-01-15T10:30:00.1Z", true},
			{"2 digit fractional", "2024-01-15T10:30:00.12Z", true},
			{"3 digit fractional", "2024-01-15T10:30:00.123Z", true},
			{"6 digit fractional", "2024-01-15T10:30:00.123456Z", true},
			{"9 digit fractional", "2024-01-15T10:30:00.123456789Z", true},
			{"fractional with +00:00", "2024-01-15T10:30:00.123+00:00", true},
		}

		property.Operator = "is_date_after"
		property.Value = "2024-01-01T00:00:00Z"

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("created_at", tc.dateStr))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch, "Failed for date: %s", tc.dateStr)
			})
		}

		// Test mixing fractional seconds with non-fractional
		property.Value = "2024-06-15T10:30:00Z"
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:30:00.999Z"))
		require.NoError(t, err)
		require.True(t, isMatch) // .999 is after :00 (operator is still is_date_after)

		// Test +00:00 equivalent to Z
		property.Value = "2024-06-15T10:30:00+00:00"
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "2024-06-15T10:30:00Z"))
		require.NoError(t, err)
		require.False(t, isMatch) // Equal times, not after
	})

	t.Run("Relative dates", func(t *testing.T) {
		now := time.Now()

		// Test is_date_after with relative date
		property := FlagProperty{
			Type:     "person",
			Key:      "created_at",
			Value:    "-7d", // 7 days ago
			Operator: "is_date_after",
		}

		// Should match: 3 days ago is after 7 days ago
		threeDaysAgo := now.AddDate(0, 0, -3).Format(time.RFC3339)
		isMatch, err := matchProperty(property, NewProperties().Set("created_at", threeDaysAgo))
		require.NoError(t, err)
		require.True(t, isMatch)

		// Should not match: 10 days ago is before 7 days ago
		tenDaysAgo := now.AddDate(0, 0, -10).Format(time.RFC3339)
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", tenDaysAgo))
		require.NoError(t, err)
		require.False(t, isMatch)

		// Test is_date_before with relative date
		property.Operator = "is_date_before"

		// Should match: 10 days ago is before 7 days ago
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", tenDaysAgo))
		require.NoError(t, err)
		require.True(t, isMatch)
	})

	t.Run("Various relative date formats", func(t *testing.T) {
		testCases := []struct {
			name         string
			relativeDate string
			shouldParse  bool
		}{
			{"1 hour", "1h", true},
			{"7 days", "7d", true},
			{"2 weeks", "2w", true},
			{"3 months", "3m", true},
			{"1 year", "1y", true},
			{"large number rejected", "10000d", false},
			{"invalid format", "invalid", false},
			{"no number", "d", false},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := parseRelativeDate(tc.relativeDate)
				if tc.shouldParse {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	})

	t.Run("Error handling", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "created_at",
			Value:    "2024-12-31T23:59:59Z",
			Operator: "is_date_before",
		}

		// Test with non-string value
		isMatch, err := matchProperty(property, NewProperties().Set("created_at", 12345))
		require.Error(t, err)
		require.False(t, isMatch)

		// Test with invalid date format
		isMatch, err = matchProperty(property, NewProperties().Set("created_at", "invalid-date"))
		require.Error(t, err)
		require.False(t, isMatch)
	})
}

func TestParseSemver(t *testing.T) {
	t.Run("basic parsing", func(t *testing.T) {
		testCases := []struct {
			input    string
			expected semverTuple
		}{
			{"1.2.3", semverTuple{1, 2, 3}},
			{"0.0.0", semverTuple{0, 0, 0}},
			{"10.20.30", semverTuple{10, 20, 30}},
		}

		for _, tc := range testCases {
			t.Run(tc.input, func(t *testing.T) {
				result, err := parseSemver(tc.input)
				require.NoError(t, err)
				require.Equal(t, tc.expected, result)
			})
		}
	})

	t.Run("v prefix", func(t *testing.T) {
		result, err := parseSemver("v1.2.3")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)

		result, err = parseSemver("V1.2.3")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)
	})

	t.Run("whitespace", func(t *testing.T) {
		result, err := parseSemver("  1.2.3  ")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)

		result, err = parseSemver(" v1.2.3 ")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)
	})

	t.Run("pre-release suffixes stripped", func(t *testing.T) {
		result, err := parseSemver("1.2.3-alpha")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)

		result, err = parseSemver("1.2.3-alpha.1")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)

		result, err = parseSemver("1.2.3-rc.1+build.123")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)
	})

	t.Run("build metadata stripped", func(t *testing.T) {
		result, err := parseSemver("1.2.3+build.123")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)
	})

	t.Run("partial versions default to zero", func(t *testing.T) {
		result, err := parseSemver("1.2")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 0}, result)

		result, err = parseSemver("1")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 0, 0}, result)
	})

	t.Run("extra components ignored", func(t *testing.T) {
		result, err := parseSemver("1.2.3.4")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)

		result, err = parseSemver("1.2.3.4.5.6")
		require.NoError(t, err)
		require.Equal(t, semverTuple{1, 2, 3}, result)
	})

	t.Run("leading zeros rejected per semver 2.0.0 §2", func(t *testing.T) {
		invalidCases := []string{
			"01.2.3",
			"1.02.3",
			"1.2.03",
			"01.02.03",
			"1.07.3",
			"001.2.3",
		}
		for _, input := range invalidCases {
			t.Run(input, func(t *testing.T) {
				_, err := parseSemver(input)
				require.Error(t, err, "expected error for input: %s", input)
			})
		}

		// A literal "0" component is fine
		validCases := []string{"0.1.0", "1.0.0", "0.0.0"}
		for _, input := range validCases {
			t.Run(input, func(t *testing.T) {
				_, err := parseSemver(input)
				require.NoError(t, err, "expected no error for valid input: %s", input)
			})
		}
	})

	t.Run("invalid values", func(t *testing.T) {
		invalidCases := []string{
			"",
			"   ",
			"v",
			"abc",
			"1.2.abc",
			".1.2.3",
			"a.b.c",
		}

		for _, input := range invalidCases {
			t.Run(input, func(t *testing.T) {
				_, err := parseSemver(input)
				require.Error(t, err)
			})
		}
	})

	t.Run("empty components rejected", func(t *testing.T) {
		// These malformed inputs should be rejected, not silently parsed
		invalidCases := []string{
			"1..3",  // empty minor
			"1.2.",  // empty patch (trailing dot)
			"1.",    // trailing dot with no minor
			"1.2..", // double trailing dot
			".1.2",  // leading dot (empty major)
		}

		for _, input := range invalidCases {
			t.Run(input, func(t *testing.T) {
				_, err := parseSemver(input)
				require.Error(t, err, "expected error for input: %s", input)
			})
		}
	})

	t.Run("malformed pre-release inputs rejected", func(t *testing.T) {
		// Inputs where the core version is malformed should be rejected
		invalidCases := []string{
			"-alpha", // no version before pre-release
			"+build", // no version before build metadata
			"1.-2.3", // negative in wrong position (looks like suffix delimiter)
		}

		for _, input := range invalidCases {
			t.Run(input, func(t *testing.T) {
				_, err := parseSemver(input)
				require.Error(t, err, "expected error for input: %s", input)
			})
		}
	})
}

func TestMatchPropertySemverEq(t *testing.T) {
	t.Run("exact match", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3"))
		require.NoError(t, err)
		require.True(t, isMatch)

		isMatch, err = matchProperty(property, NewProperties().Set("version", "1.2.4"))
		require.NoError(t, err)
		require.False(t, isMatch)
	})

	t.Run("pre-release equals base version", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3-alpha.1"))
		require.NoError(t, err)
		require.True(t, isMatch)
	})

	t.Run("partial versions", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.0"))
		require.NoError(t, err)
		require.True(t, isMatch)
	})

	t.Run("v prefix", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "v1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3"))
		require.NoError(t, err)
		require.True(t, isMatch)

		isMatch, err = matchProperty(property, NewProperties().Set("version", "v1.2.3"))
		require.NoError(t, err)
		require.True(t, isMatch)
	})
}

func TestMatchPropertySemverNeq(t *testing.T) {
	property := FlagProperty{
		Type:     "person",
		Key:      "version",
		Value:    "1.2.3",
		Operator: "semver_neq",
	}

	isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3"))
	require.NoError(t, err)
	require.False(t, isMatch)

	isMatch, err = matchProperty(property, NewProperties().Set("version", "1.2.4"))
	require.NoError(t, err)
	require.True(t, isMatch)

	isMatch, err = matchProperty(property, NewProperties().Set("version", "2.0.0"))
	require.NoError(t, err)
	require.True(t, isMatch)
}

func TestMatchPropertySemverOrdering(t *testing.T) {
	tests := []struct {
		operator string
		cases    map[string]bool
	}{
		{"semver_gt", map[string]bool{"1.2.4": true, "1.3.0": true, "2.0.0": true, "1.2.3": false, "1.2.2": false, "1.1.9": false, "0.9.9": false}},
		{"semver_gte", map[string]bool{"1.2.4": true, "1.3.0": true, "2.0.0": true, "1.2.3": true, "1.2.2": false, "1.1.9": false, "0.9.9": false}},
		{"semver_lt", map[string]bool{"1.2.2": true, "1.1.9": true, "0.9.9": true, "1.2.3": false, "1.2.4": false, "1.3.0": false, "2.0.0": false}},
		{"semver_lte", map[string]bool{"1.2.2": true, "1.1.9": true, "0.9.9": true, "1.2.3": true, "1.2.4": false, "1.3.0": false, "2.0.0": false}},
	}

	for _, tt := range tests {
		t.Run(tt.operator, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "version", Value: "1.2.3", Operator: tt.operator}
			for version, expected := range tt.cases {
				t.Run(version, func(t *testing.T) {
					isMatch, err := matchProperty(property, NewProperties().Set("version", version))
					require.NoError(t, err)
					require.Equal(t, expected, isMatch)
				})
			}
		})
	}
}

func TestMatchPropertySemverTilde(t *testing.T) {
	// ~1.2.3 means >=1.2.3 and <1.3.0
	property := FlagProperty{
		Type:     "person",
		Key:      "version",
		Value:    "1.2.3",
		Operator: "semver_tilde",
	}

	testCases := []struct {
		version  string
		expected bool
	}{
		// In range
		{"1.2.3", true},  // Lower bound (inclusive)
		{"1.2.4", true},  // Within range
		{"1.2.99", true}, // Near upper bound
		// Out of range
		{"1.3.0", false}, // Upper bound (exclusive)
		{"1.2.2", false}, // Below lower bound
		{"1.1.0", false}, // Too low
		{"2.0.0", false}, // Too high
	}

	for _, tc := range testCases {
		t.Run(tc.version, func(t *testing.T) {
			isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
			require.NoError(t, err)
			require.Equal(t, tc.expected, isMatch)
		})
	}

	t.Run("tilde with partial version", func(t *testing.T) {
		// ~1.2 means >=1.2.0 and <1.3.0
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2",
			Operator: "semver_tilde",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.0"))
		require.NoError(t, err)
		require.True(t, isMatch)

		isMatch, err = matchProperty(property, NewProperties().Set("version", "1.2.5"))
		require.NoError(t, err)
		require.True(t, isMatch)

		isMatch, err = matchProperty(property, NewProperties().Set("version", "1.3.0"))
		require.NoError(t, err)
		require.False(t, isMatch)
	})
}

func TestMatchPropertySemverCaret(t *testing.T) {
	t.Run("major > 0: ^1.2.3 means >=1.2.3 <2.0.0", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_caret",
		}

		testCases := []struct {
			version  string
			expected bool
		}{
			{"1.2.3", true},   // Lower bound (inclusive)
			{"1.2.4", true},   // Within range
			{"1.3.0", true},   // Within range
			{"1.99.99", true}, // Near upper bound
			{"2.0.0", false},  // Upper bound (exclusive)
			{"1.2.2", false},  // Below lower bound
			{"0.9.9", false},  // Too low
			{"3.0.0", false},  // Too high
		}

		for _, tc := range testCases {
			t.Run(tc.version, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch)
			})
		}
	})

	t.Run("major == 0, minor > 0: ^0.2.3 means >=0.2.3 <0.3.0", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "0.2.3",
			Operator: "semver_caret",
		}

		testCases := []struct {
			version  string
			expected bool
		}{
			{"0.2.3", true},  // Lower bound (inclusive)
			{"0.2.4", true},  // Within range
			{"0.2.99", true}, // Near upper bound
			{"0.3.0", false}, // Upper bound (exclusive)
			{"0.2.2", false}, // Below lower bound
			{"0.1.9", false}, // Too low
			{"1.0.0", false}, // Too high
		}

		for _, tc := range testCases {
			t.Run(tc.version, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch)
			})
		}
	})

	t.Run("major == 0, minor == 0: ^0.0.3 means >=0.0.3 <0.0.4", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "0.0.3",
			Operator: "semver_caret",
		}

		testCases := []struct {
			version  string
			expected bool
		}{
			{"0.0.3", true},  // Lower bound (inclusive)
			{"0.0.4", false}, // Upper bound (exclusive)
			{"0.0.2", false}, // Below lower bound
			{"0.1.0", false}, // Too high
		}

		for _, tc := range testCases {
			t.Run(tc.version, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch)
			})
		}
	})
}

func TestMatchPropertySemverWildcard(t *testing.T) {
	t.Run("1.* means >=1.0.0 <2.0.0", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.*",
			Operator: "semver_wildcard",
		}

		testCases := []struct {
			version  string
			expected bool
		}{
			{"1.0.0", true},   // Lower bound (inclusive)
			{"1.0.1", true},   // Within range
			{"1.5.0", true},   // Within range
			{"1.99.99", true}, // Near upper bound
			{"2.0.0", false},  // Upper bound (exclusive)
			{"0.9.9", false},  // Too low
			{"3.0.0", false},  // Too high
		}

		for _, tc := range testCases {
			t.Run(tc.version, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch)
			})
		}
	})

	t.Run("1.2.* means >=1.2.0 <1.3.0", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.*",
			Operator: "semver_wildcard",
		}

		testCases := []struct {
			version  string
			expected bool
		}{
			{"1.2.0", true},  // Lower bound (inclusive)
			{"1.2.5", true},  // Within range
			{"1.2.99", true}, // Near upper bound
			{"1.3.0", false}, // Upper bound (exclusive)
			{"1.1.9", false}, // Too low
			{"2.0.0", false}, // Too high
		}

		for _, tc := range testCases {
			t.Run(tc.version, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", tc.version))
				require.NoError(t, err)
				require.Equal(t, tc.expected, isMatch)
			})
		}
	})

	t.Run("wildcard without asterisk treated as major version match", func(t *testing.T) {
		// Test that "1" alone matches same as "1.*"
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1",
			Operator: "semver_wildcard",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.5.0"))
		require.NoError(t, err)
		require.True(t, isMatch)

		isMatch, err = matchProperty(property, NewProperties().Set("version", "2.0.0"))
		require.NoError(t, err)
		require.False(t, isMatch)
	})
}

func TestMatchPropertySemverErrorHandling(t *testing.T) {
	t.Run("missing property key", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("other_key", "1.2.3"))
		require.Error(t, err)
		require.False(t, isMatch)

		var inconclusiveErr *InconclusiveMatchError
		require.True(t, errors.As(err, &inconclusiveErr))
	})

	t.Run("null/nil property value", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", nil))
		require.Error(t, err)
		require.False(t, isMatch)
	})

	t.Run("non-string property value", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", 123))
		require.Error(t, err)
		require.False(t, isMatch)

		var inconclusiveErr *InconclusiveMatchError
		require.True(t, errors.As(err, &inconclusiveErr))
	})

	t.Run("invalid semver in property value", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "not-a-semver"))
		require.Error(t, err)
		require.False(t, isMatch)

		var inconclusiveErr *InconclusiveMatchError
		require.True(t, errors.As(err, &inconclusiveErr))
	})

	t.Run("invalid semver in flag value", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "not-a-semver",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3"))
		require.Error(t, err)
		require.False(t, isMatch)

		var inconclusiveErr *InconclusiveMatchError
		require.True(t, errors.As(err, &inconclusiveErr))
	})

	t.Run("empty string semver", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", ""))
		require.Error(t, err)
		require.False(t, isMatch)
	})

	t.Run("invalid wildcard pattern", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "*",
			Operator: "semver_wildcard",
		}

		isMatch, err := matchProperty(property, NewProperties().Set("version", "1.2.3"))
		require.Error(t, err)
		require.False(t, isMatch)
	})

	t.Run("leading-zero property value rejected", func(t *testing.T) {
		property := FlagProperty{
			Type:     "person",
			Key:      "version",
			Value:    "1.2.3",
			Operator: "semver_eq",
		}

		for _, badValue := range []string{"01.2.3", "1.02.3", "1.2.03", "1.07.3", "001.2.3"} {
			t.Run(badValue, func(t *testing.T) {
				isMatch, err := matchProperty(property, NewProperties().Set("version", badValue))
				require.Error(t, err)
				require.False(t, isMatch)

				var inconclusiveErr *InconclusiveMatchError
				require.True(t, errors.As(err, &inconclusiveErr))
			})
		}
	})

	t.Run("leading-zero flag value rejected for caret/tilde/wildcard", func(t *testing.T) {
		cases := []struct {
			operator string
			value    string
		}{
			{"semver_caret", "1.07.0"},
			{"semver_tilde", "1.07.0"},
			{"semver_wildcard", "01.*"},
			{"semver_gt", "01.2.3"},
		}
		for _, c := range cases {
			t.Run(c.operator+"/"+c.value, func(t *testing.T) {
				property := FlagProperty{
					Type:     "person",
					Key:      "version",
					Value:    c.value,
					Operator: c.operator,
				}
				isMatch, err := matchProperty(property, NewProperties().Set("version", "2.0.0"))
				require.Error(t, err)
				require.False(t, isMatch)

				var inconclusiveErr *InconclusiveMatchError
				require.True(t, errors.As(err, &inconclusiveErr))
			})
		}
	})
}

func TestSemverCompareTo(t *testing.T) {
	testCases := []struct {
		a        semverTuple
		b        semverTuple
		expected int
	}{
		// Equal
		{semverTuple{1, 2, 3}, semverTuple{1, 2, 3}, 0},
		{semverTuple{0, 0, 0}, semverTuple{0, 0, 0}, 0},
		// Major difference
		{semverTuple{2, 0, 0}, semverTuple{1, 9, 9}, 1},
		{semverTuple{1, 9, 9}, semverTuple{2, 0, 0}, -1},
		// Minor difference
		{semverTuple{1, 3, 0}, semverTuple{1, 2, 9}, 1},
		{semverTuple{1, 2, 9}, semverTuple{1, 3, 0}, -1},
		// Patch difference
		{semverTuple{1, 2, 4}, semverTuple{1, 2, 3}, 1},
		{semverTuple{1, 2, 3}, semverTuple{1, 2, 4}, -1},
	}

	for _, tc := range testCases {
		name := tc.a.String() + " vs " + tc.b.String()
		t.Run(name, func(t *testing.T) {
			result := tc.a.compareTo(tc.b)
			require.Equal(t, tc.expected, result)
		})
	}
}

// Helper for test naming
func (s semverTuple) String() string {
	return strconv.Itoa(s.major) + "." + strconv.Itoa(s.minor) + "." + strconv.Itoa(s.patch)
}

func TestMatchPropertySemverErrorsEscapeValues(t *testing.T) {
	const quoted = `1.0'"x`
	for _, test := range []struct {
		operator, propertyValue, flagValue, want string
	}{
		{"semver_eq", quoted, "1.2.3", `property value "1.0'\"x" is not a valid semver`},
		{"semver_eq", "1.2.3", quoted, `flag semver value "1.0'\"x" is not a valid semver`},
		{"semver_tilde", quoted, "1.2.3", `property value "1.0'\"x" is not a valid semver`},
		{"semver_tilde", "1.2.3", quoted, `flag semver value "1.0'\"x" is not valid for tilde operator`},
		{"semver_caret", quoted, "1.2.3", `property value "1.0'\"x" is not a valid semver`},
		{"semver_caret", "1.2.3", quoted, `flag semver value "1.0'\"x" is not valid for caret operator`},
		{"semver_wildcard", quoted, "1.2.*", `property value "1.0'\"x" is not a valid semver`},
		{"semver_wildcard", "1.2.3", quoted, `flag semver value "1.0'\"x" is not valid for wildcard operator`},
	} {
		t.Run(test.operator+" "+test.want, func(t *testing.T) {
			property := FlagProperty{Type: "person", Key: "version", Value: test.flagValue, Operator: test.operator}
			_, err := matchProperty(property, NewProperties().Set("version", test.propertyValue))
			var inconclusive *InconclusiveMatchError
			require.ErrorAs(t, err, &inconclusive)
			require.Equal(t, test.want, inconclusive.Error())
		})
	}
}

func TestSubtractMonthsAndYearsClampAfterEveryStep(t *testing.T) {
	testCases := []struct {
		now      string
		subtract func(time.Time, int) time.Time
		amount   int
		want     string
	}{
		{"2025-03-31T12:00:00Z", subtractMonths, 1, "2025-02-28T12:00:00Z"},
		{"2024-03-31T12:00:00Z", subtractMonths, 1, "2024-02-29T12:00:00Z"},
		{"2025-03-31T12:00:00Z", subtractMonths, 2, "2025-01-28T12:00:00Z"},
		{"2025-05-31T12:00:00Z", subtractMonths, 1, "2025-04-30T12:00:00Z"},
		{"2025-05-31T12:00:00Z", subtractMonths, 4, "2025-01-28T12:00:00Z"},
		{"2025-01-31T12:00:00Z", subtractMonths, 1, "2024-12-31T12:00:00Z"},
		{"2025-03-30T12:00:00Z", subtractMonths, 13, "2024-02-28T12:00:00Z"},
		{"2024-02-29T12:00:00Z", subtractMonths, 0, "2024-02-29T12:00:00Z"},
		{"2024-02-29T12:00:00Z", subtractYears, 1, "2023-02-28T12:00:00Z"},
		{"2024-02-29T12:00:00Z", subtractYears, 4, "2020-02-28T12:00:00Z"},
		{"2024-03-31T12:00:00Z", subtractYears, 4, "2020-03-31T12:00:00Z"},
		{"2024-02-29T12:00:00Z", subtractYears, 0, "2024-02-29T12:00:00Z"},
	}

	for _, tc := range testCases {
		now, err := time.Parse(time.RFC3339, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		got := tc.subtract(now, tc.amount).Format(time.RFC3339)
		if got != tc.want {
			t.Errorf("from %s minus %d: got %s, want %s", tc.now, tc.amount, got, tc.want)
		}
	}
}
