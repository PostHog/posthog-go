package posthog

import (
	"encoding/json"
	"time"
)

var _ Message = (*Exception)(nil)

// Exception represents an error tracking exception event.
// Enqueue validates DistinctId and ExceptionList (or obtains DistinctId from request context),
// fills Type, Uuid, Timestamp, and DisableGeoIP, then sends the message as a $exception event.
type Exception struct {
	// Type is reserved for SDK serialization and is overwritten by Enqueue.
	// Deprecated: this field is ignored by PostHog ingestion and is kept for backwards compatibility.
	Type string
	// Uuid is an optional event UUID. If empty, Enqueue generates a random UUID.
	// If set, it must be a valid UUID; invalid values are replaced with a generated UUID.
	Uuid string

	// DistinctId identifies the user or entity associated with the exception.
	// When using EnqueueWithContext, this can be inherited from RequestContext.
	DistinctId string
	// DebugImages lists the binary images referenced by "native" stack
	// frames, sent as $debug_images for server-side symbolication.
	DebugImages []DebugImage
	// Timestamp is the event timestamp. UTC is preferred; non-UTC values are
	// converted to the equivalent UTC instant. If zero, Enqueue uses the current time.
	Timestamp time.Time
	// Properties are custom event properties flattened into the exception event.
	Properties Properties
	// Options are per-event capture options, sent unchanged. See Options.
	Options Options
	// DisableGeoIP reports whether the event sets $geoip_disable. Enqueue sets
	// it from Config.GetDisableGeoIP, then from the $geoip_disable value left
	// after BeforeSend. To change $geoip_disable, set the property.
	DisableGeoIP bool
	// IsServer reports whether the event sets $is_server. Enqueue sets it from
	// Config.GetIsServer, then from the $is_server value left after BeforeSend.
	// To change $is_server, set the property.
	IsServer bool

	// ExceptionList is the list of exception items sent as $exception_list. It must be non-empty.
	ExceptionList []ExceptionItem
	// ExceptionFingerprint optionally overrides PostHog's default exception grouping fingerprint.
	ExceptionFingerprint *string
}

// ExceptionItem describes one exception in an Exception event.
type ExceptionItem struct {
	// Type is rendered as the exception title in the PostHog UI.
	Type string `json:"type"`
	// Value is rendered as the exception description in the PostHog UI.
	Value string `json:"value"`
	// Mechanism describes how the exception was produced or handled.
	Mechanism *ExceptionMechanism `json:"mechanism,omitempty"`
	// Stacktrace contains stack frames for the exception. Use StackTraceExtractor to generate it.
	Stacktrace *ExceptionStacktrace `json:"stacktrace,omitempty"`
}

// ExceptionMechanism describes how an exception entered the event and how it
// relates to the other entries of $exception_list. Leave a field unset when its
// value is unknown.
type ExceptionMechanism struct {
	// Type names how the exception entered the event, such as "generic",
	// "logger" or "middleware" for the first entry. Enqueue sets "chained" on
	// later entries that leave it empty.
	Type string `json:"type,omitempty"`
	// Handled reports whether the exception was handled by application code.
	Handled *bool `json:"handled,omitempty"`
	// Source names a nested exception's relationship to its parent, such as
	// "cause", "unwrap" or "member". Enqueue drops it from the first entry,
	// which has no parent.
	Source string `json:"source,omitempty"`
	// Synthetic reports whether the exception was synthesized by instrumentation.
	Synthetic *bool `json:"synthetic,omitempty"`
	// ExceptionId identifies the entry within the event. Enqueue numbers the
	// entries by their position unless every entry carries a valid ExceptionId,
	// with 0 on the first, and every later entry a valid ParentId.
	ExceptionId *int `json:"exception_id,omitempty"`
	// ParentId is the ExceptionId of an earlier entry this one was reached
	// from. Enqueue links each later entry to the one before it unless the
	// list's own linkage is valid.
	ParentId *int `json:"parent_id,omitempty"`
}

// ExceptionStacktrace is a PostHog-compatible stack trace.
type ExceptionStacktrace struct {
	// Type is the stack trace representation type. The default extractor uses "raw".
	Type string `json:"type"`
	// Frames is the ordered list of stack frames.
	Frames []StackFrame `json:"frames"`
}

// StackFrame represents a single "Frame" within a stack trace.
// Documentation about the available fields can be found here:
// https://github.com/PostHog/posthog/blob/39b9326320c23acbdc6e96a8beb41b30d3c99099/rust/cymbal/src/langs/go.rs#L7
type StackFrame struct {
	// Filename is the source file path for the frame.
	Filename string `json:"filename"`
	// LineNo is the one-based source line number.
	LineNo int `json:"lineno"`
	// Function is the fully qualified function name.
	Function string `json:"function"`
	// InApp reports whether the frame is considered application code.
	InApp bool `json:"in_app"`
	// Synthetic reports whether the frame was synthesized by instrumentation.
	Synthetic bool `json:"synthetic"`
	// Platform identifies the runtime platform; plain Go frames use "go",
	// frames with raw addresses for server-side symbolication use "native".
	Platform string `json:"platform"`
	// Lang is a display-language hint for "native" frames; Go frames use "go".
	Lang string `json:"lang,omitempty"`
	// InstructionAddr is the raw return address for the frame's physical
	// group, as hex. The server symbolicates it against uploaded debug
	// symbols.
	InstructionAddr string `json:"instruction_addr,omitempty"`
	// SymbolAddr is the start address of the enclosing function, as hex.
	SymbolAddr string `json:"symbol_addr,omitempty"`
	// ImageAddr is the load address of the image containing the instruction.
	ImageAddr string `json:"image_addr,omitempty"`
	// ClientResolved reports that Function, Filename, and LineNo were
	// resolved in-process from the Go runtime's symbol table.
	ClientResolved bool `json:"client_resolved,omitempty"`
	// Inline marks a frame the runtime synthesized for a call inlined into
	// the preceding physical frame, which carries the same InstructionAddr.
	// The server resolves the group's address once and either replaces the
	// whole group with its own expansion or keeps the client frames verbatim.
	Inline bool `json:"inline,omitempty"`
}

// ExceptionInApi is the wire-format payload produced from an Exception message.
type ExceptionInApi struct {
	// Type is the legacy message type sent to the batch API.
	// Deprecated: this field is ignored by PostHog ingestion and is kept for backwards compatibility.
	Type string `json:"type"`
	// Uuid is the valid event UUID sent to the batch API.
	Uuid string `json:"uuid"`
	// Library is the $lib the event is stored with.
	Library string `json:"library"`
	// LibraryVersion is the $lib_version the event is stored with.
	LibraryVersion string `json:"library_version"`
	// Timestamp is the event timestamp sent to the batch API in UTC.
	Timestamp time.Time `json:"timestamp"`
	// Event is always $exception for Exception messages.
	Event string `json:"event"`
	// Properties contains built-in and custom exception properties.
	Properties ExceptionInApiProperties `json:"properties"`
}

// ExceptionInApiProperties is the wire-format properties object for an Exception message.
type ExceptionInApiProperties struct {
	sysContext
	// Lib is the $lib the event is stored with.
	Lib string `json:"$lib"`
	// LibVersion is the $lib_version the event is stored with.
	LibVersion string `json:"$lib_version"`
	// IsServer marks the event as originating from a server-side SDK.
	// Omitted entirely when nil (Config.IsServer resolved to false).
	IsServer *bool `json:"$is_server,omitempty"`
	// DistinctId is the user distinct ID associated with the exception.
	DistinctId string `json:"distinct_id"`
	// DisableGeoIP is sent as $geoip_disable when GeoIP lookup is disabled.
	DisableGeoIP bool `json:"$geoip_disable,omitempty"`
	// DebugImages is sent as $debug_images when "native" frames are present.
	DebugImages []DebugImage `json:"$debug_images,omitempty"`
	// ExceptionList is sent as $exception_list.
	ExceptionList []ExceptionItem `json:"$exception_list"`
	// ExceptionFingerprint is sent as $exception_fingerprint when provided.
	ExceptionFingerprint *string `json:"$exception_fingerprint,omitempty"`

	// Custom is flattened into the wire "properties" on marshal.
	// Typed fields win on collision.
	Custom Properties `json:"-"`
}

// MarshalJSON lets users add extra keys (via Custom) to the event's
// JSON output next to the built-in ones like $lib and distinct_id.
// If a custom key clashes with a built-in, we keep ours and drop theirs.
func (p ExceptionInApiProperties) MarshalJSON() ([]byte, error) {
	type alias ExceptionInApiProperties
	typedBytes, err := json.Marshal(alias(p))
	if err != nil {
		return nil, err
	}

	if len(p.Custom) == 0 {
		return typedBytes, nil
	}

	var merged map[string]json.RawMessage
	if err := json.Unmarshal(typedBytes, &merged); err != nil {
		return nil, err
	}

	for k, v := range p.Custom {
		if _, exists := merged[k]; exists {
			continue
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		merged[k] = vb
	}

	return json.Marshal(merged)
}

func (msg Exception) internal() { panic(unimplementedError) }

// Validate checks that the exception has a DistinctId and at least one valid ExceptionItem.
func (msg Exception) Validate() error {
	if len(msg.DistinctId) == 0 {
		return FieldError{
			Type:  "posthog.Exception",
			Name:  "DistinctId",
			Value: msg.DistinctId,
		}
	}
	if len(msg.ExceptionList) == 0 {
		return FieldError{
			Type:  "posthog.Exception",
			Name:  "ExceptionList",
			Value: []ExceptionItem{},
		}
	}
	for _, item := range msg.ExceptionList {
		if err := item.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// Validate checks that the exception item has Type and Value set.
func (msg ExceptionItem) Validate() error {
	if msg.Type == "" {
		return FieldError{
			Type:  "posthog.Exception",
			Name:  "Type",
			Value: msg.Type,
		}
	}
	if msg.Value == "" {
		return FieldError{
			Type:  "posthog.Exception",
			Name:  "Value",
			Value: msg.Value,
		}
	}

	return nil
}

// APIfy converts an Exception message into the PostHog batch API representation.
func (msg Exception) APIfy() APIMessage {
	library, libVersion := libIdentity(msg.Properties)

	var isServer *bool
	if msg.IsServer {
		isServer = Ptr(true)
	}

	return ExceptionInApi{
		Type:           msg.Type, // set to "exception" by Enqueue switch
		Uuid:           msg.Uuid,
		Event:          "$exception",
		Library:        library,
		LibraryVersion: libVersion,
		Timestamp:      msg.Timestamp.UTC(),
		Properties: ExceptionInApiProperties{
			sysContext:           getSystemContext(),
			Lib:                  library,
			LibVersion:           libVersion,
			IsServer:             isServer,
			DistinctId:           msg.DistinctId,
			DisableGeoIP:         msg.DisableGeoIP,
			DebugImages:          msg.DebugImages,
			ExceptionList:        linkExceptionList(msg.ExceptionList),
			ExceptionFingerprint: msg.ExceptionFingerprint,
			Custom:               msg.Properties,
		},
	}
}

// NewDefaultException builds an Exception with a default stack trace.
//
// The timestamp parameter becomes Exception.Timestamp; UTC is preferred, and
// Enqueue converts non-UTC values to the equivalent UTC instant. distinctID becomes
// Exception.DistinctId, title becomes the first ExceptionItem.Type, and
// description becomes the first ExceptionItem.Value. It is a manual capture:
// the item's mechanism has type "generic", handled true and synthetic true,
// because the stack is generated here rather than taken from an error, and
// $exception_level is "error". The returned Exception is ready to pass to
// Client.Enqueue. Build Exception manually if you need custom properties,
// fingerprints, mechanisms, or stack frames.
//
//	if err := doWork(); err != nil {
//		_ = client.Enqueue(posthog.NewDefaultException(
//			time.Now().UTC(),
//			"user_123",
//			"work_failed",
//			err.Error(),
//		))
//	}
func NewDefaultException(
	timestamp time.Time,
	distinctID, title, description string,
) Exception {
	defaultStackTrace := DefaultStackTraceExtractor{InAppDecider: SimpleInAppDecider}

	return Exception{
		DistinctId: distinctID,
		Timestamp:  timestamp,
		Properties: NewProperties().Set(propertyExceptionLevel, exceptionLevelError),
		ExceptionList: []ExceptionItem{
			{
				Type:       title,
				Value:      description,
				Mechanism:  boundaryMechanism(exceptionMechanismGeneric, true, true),
				Stacktrace: defaultStackTrace.GetStackTrace(3),
			},
		},
		DebugImages: defaultStackTrace.GetDebugImages(),
	}
}
