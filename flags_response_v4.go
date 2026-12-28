package posthog

import (
	"bytes"
	"errors"
	"math"
	"strconv"

	json "github.com/goccy/go-json"
)

// This file reads the flag records of the /flags?v=4 response.
//
// A record there carries one typed value (boolean, string, number, object or
// null) instead of enabled and variant, plus a structured reason and rule
// metadata. A record without a value comes from a server that does not serve
// v=4 and answered with the older record: its value is variant, or enabled when
// there is no variant, and its config version is 1.
//
// The public FlagDetail holds the legacy rendering of the value, so every getter
// and event reads the same values from both records. The typed record stays on
// the detail in an unexported field.

// flagsWithoutTypedValuesMessage is logged once per client, the first time a
// /flags response has a record without a typed value.
const flagsWithoutTypedValuesMessage = "[FEATURE FLAGS] The /flags response has no typed flag values, so the server may not support /flags?v=4. Its flags are read as config version 1."

// flagRecord is a /flags flag record as the SDK read it. It is internal: typed
// accessors and exposure events are not part of the public API yet.
type flagRecord struct {
	// value is the raw JSON of the typed value. It is nil when the flag has no
	// value, failed, or could not be read.
	value json.RawMessage
	// failed reports a flag the server could not evaluate or a record the SDK
	// could not read.
	failed bool
	// unreadableField is the wire path of the known field whose JSON type is
	// wrong, such as metadata.id. It is empty for a readable record.
	unreadableField string
	reasonCode      string
	conditionIndex  *int
	// configVersion is the flag's configuration format, or 0 when a typed record
	// has none.
	configVersion int
	ruleType      string
	ruleID        string
	variantKey    string
	forcedVariant bool
}

// unreadableFieldError names the known field that has the wrong JSON type.
type unreadableFieldError struct{ field string }

func (e *unreadableFieldError) Error() string {
	return "unreadable flag record field " + e.field
}

type wireFlagRecord struct {
	Key      json.RawMessage `json:"key"`
	Value    json.RawMessage `json:"value"`
	Enabled  json.RawMessage `json:"enabled"`
	Variant  json.RawMessage `json:"variant"`
	Failed   json.RawMessage `json:"failed"`
	Reason   json.RawMessage `json:"reason"`
	Metadata json.RawMessage `json:"metadata"`
}

type wireFlagReason struct {
	Code           json.RawMessage `json:"code"`
	Description    json.RawMessage `json:"description"`
	ConditionIndex json.RawMessage `json:"condition_index"`
}

type wireFlagMetadata struct {
	ID            json.RawMessage `json:"id"`
	Version       json.RawMessage `json:"version"`
	Payload       json.RawMessage `json:"payload"`
	Description   json.RawMessage `json:"description"`
	HasExperiment json.RawMessage `json:"has_experiment"`
	ConfigVersion json.RawMessage `json:"config_version"`
	RuleType      json.RawMessage `json:"rule_type"`
	RuleID        json.RawMessage `json:"rule_id"`
	VariantKey    json.RawMessage `json:"variant_key"`
	ForcedVariant json.RawMessage `json:"forced_variant"`
	ExperimentID  json.RawMessage `json:"experiment_id"`
}

// readFlagDetail reads one record of a /flags response. key is the record's map
// key, which is always the flag key. A known field with the wrong JSON type makes
// only this record unreadable: it reads as a flag that failed to evaluate, and
// its siblings are unaffected. typed reports whether the record has a value.
func readFlagDetail(key string, raw json.RawMessage) (detail FlagDetail, typed bool) {
	detail, typed, err := parseFlagRecord(key, raw)
	if err == nil {
		return detail, typed
	}
	field := "record"
	var unreadable *unreadableFieldError
	if errors.As(err, &unreadable) {
		field = unreadable.field
	}
	failed := true
	return FlagDetail{
		Key:    key,
		Failed: &failed,
		record: &flagRecord{failed: true, unreadableField: field},
	}, typed
}

func parseFlagRecord(key string, raw json.RawMessage) (detail FlagDetail, typed bool, err error) {
	// A record that is not an object says nothing about the server's version.
	typed = true
	if jsonKind(raw) != '{' {
		return detail, typed, &unreadableFieldError{"record"}
	}
	var wire wireFlagRecord
	if err = json.Unmarshal(raw, &wire); err != nil {
		return detail, typed, err
	}
	typed = wire.Value != nil

	fields := fieldReader{}
	fields.str(wire.Key, "key")
	failed := fields.boolean(wire.Failed, "failed")
	reason, record := fields.reason(wire.Reason)
	metadata := fields.metadata(wire.Metadata, typed, record)
	detail = FlagDetail{Key: key, Reason: reason, Metadata: metadata, record: record}
	record.failed = failed != nil && *failed
	if record.failed {
		detail.Failed = failed
	}

	if typed {
		fields.renderValue(wire.Value, &detail)
	} else {
		if enabled := fields.boolean(wire.Enabled, "enabled"); enabled != nil {
			detail.Enabled = *enabled
			record.value = wire.Enabled
		}
		if detail.Variant = fields.str(wire.Variant, "variant"); detail.Variant != nil {
			record.value = wire.Variant
		}
	}
	return detail, typed, fields.err
}

// renderValue sets the legacy rendering of a typed value on detail: a boolean as
// is, a string as the variant, null as false, and a number or object as true with
// the value as its payload. The server sends no payload with a number or object,
// and one that is present is ignored.
func (r *fieldReader) renderValue(raw json.RawMessage, detail *FlagDetail) {
	enabled := false
	var variant *string
	payload := detail.Metadata.Payload
	switch kind := jsonKind(raw); {
	case kind == 'n':
		raw = nil
	case kind == 't' || kind == 'f':
		enabled = kind == 't'
	case kind == '"':
		enabled = true
		variant = r.str(raw, "value")
	case kind == '{' || kind == '0':
		enabled = true
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			r.fail("value")
			return
		}
		payload = compact.Bytes()
	default:
		r.fail("value")
		return
	}
	// A failed record has no value, whatever it carries.
	if detail.record.failed {
		detail.Metadata.Payload = nil
		return
	}
	detail.Enabled = enabled
	detail.Variant = variant
	detail.Metadata.Payload = payload
	detail.record.value = raw
}

// fieldReader reads known fields and keeps the first one with the wrong JSON
// type. An absent or null field reads as nil.
type fieldReader struct{ err error }

func (r *fieldReader) fail(field string) {
	if r.err == nil {
		r.err = &unreadableFieldError{field}
	}
}

func (r *fieldReader) reason(raw json.RawMessage) (*FlagReason, *flagRecord) {
	record := &flagRecord{}
	if !r.object(raw, "reason") {
		return nil, record
	}
	var wire wireFlagReason
	if err := json.Unmarshal(raw, &wire); err != nil {
		r.fail("reason")
		return nil, record
	}
	reason := &FlagReason{
		Code:           deref(r.str(wire.Code, "reason.code")),
		Description:    deref(r.str(wire.Description, "reason.description")),
		ConditionIndex: r.integer(wire.ConditionIndex, "reason.condition_index"),
	}
	record.reasonCode = reason.Code
	record.conditionIndex = reason.ConditionIndex
	return reason, record
}

// metadata reads the metadata both records share. Rule context is read only from
// a typed record: an older record has config version 1 and any it carries is
// ignored.
func (r *fieldReader) metadata(raw json.RawMessage, typed bool, record *flagRecord) FlagMetadata {
	if !typed {
		record.configVersion = 1
	}
	if !r.object(raw, "metadata") {
		return FlagMetadata{}
	}
	var wire wireFlagMetadata
	if err := json.Unmarshal(raw, &wire); err != nil {
		r.fail("metadata")
		return FlagMetadata{}
	}
	if typed {
		record.configVersion = deref(r.integer(wire.ConfigVersion, "metadata.config_version"))
		record.ruleType = deref(r.str(wire.RuleType, "metadata.rule_type"))
		record.ruleID = deref(r.str(wire.RuleID, "metadata.rule_id"))
		record.variantKey = deref(r.str(wire.VariantKey, "metadata.variant_key"))
		record.forcedVariant = deref(r.boolean(wire.ForcedVariant, "metadata.forced_variant"))
		// Checked like every known field, but not kept: only config version 1
		// records carry one.
		r.integer(wire.ExperimentID, "metadata.experiment_id")
	}
	return FlagMetadata{
		ID:            deref(r.integer(wire.ID, "metadata.id")),
		Version:       deref(r.integer(wire.Version, "metadata.version")),
		Payload:       wire.Payload,
		Description:   r.str(wire.Description, "metadata.description"),
		HasExperiment: r.boolean(wire.HasExperiment, "metadata.has_experiment"),
	}
}

func (r *fieldReader) object(raw json.RawMessage, field string) bool {
	switch jsonKind(raw) {
	case 0, 'n':
		return false
	case '{':
		return true
	}
	r.fail(field)
	return false
}

func (r *fieldReader) str(raw json.RawMessage, field string) *string {
	switch jsonKind(raw) {
	case 0, 'n':
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return &s
		}
	}
	r.fail(field)
	return nil
}

func (r *fieldReader) boolean(raw json.RawMessage, field string) *bool {
	switch kind := jsonKind(raw); kind {
	case 0, 'n':
		return nil
	case 't', 'f':
		b := kind == 't'
		return &b
	}
	r.fail(field)
	return nil
}

// integer reads an integral JSON number. JSON has one number type, so 2.0 is an
// integer.
func (r *fieldReader) integer(raw json.RawMessage, field string) *int {
	switch jsonKind(raw) {
	case 0, 'n':
		return nil
	case '0':
		text := string(bytes.TrimSpace(raw))
		if i, err := strconv.Atoi(text); err == nil {
			return &i
		}
		// Beyond 2^53 a float no longer names one integer.
		if f, err := strconv.ParseFloat(text, 64); err == nil && f == math.Trunc(f) && math.Abs(f) <= 1<<53 {
			i := int(f)
			return &i
		}
	}
	r.fail(field)
	return nil
}

// jsonKind returns the first byte of a JSON value, '0' for any number and 0 for
// an absent one.
func jsonKind(raw json.RawMessage) byte {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 {
		return 0
	}
	if c := raw[0]; c != '-' && (c < '0' || c > '9') {
		return c
	}
	return '0'
}

func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
