package posthog

import (
	"time"
)

// SendFeatureFlagsValue defines the legacy Capture.SendFeatureFlags configuration interface.
type SendFeatureFlagsValue interface {
	// ShouldSend reports whether Enqueue should attach feature flag values to the Capture event.
	ShouldSend() bool
	// GetOptions returns optional feature flag evaluation parameters, or nil for boolean-only values.
	GetOptions() *SendFeatureFlagsOptions
}

// SendFeatureFlagsOptions allows granular control over legacy feature flag evaluation for Capture.
// Deprecated: Prefer Client.EvaluateFlags and Capture.Flags so captures use the exact
// flag snapshot your application branched on without another /flags request.
type SendFeatureFlagsOptions struct {
	// OnlyEvaluateLocally forces evaluation to use locally loaded flag definitions only.
	OnlyEvaluateLocally bool
	// DeviceId provides a device_id for remote flag evaluation requests.
	DeviceId *string
	// PersonProperties provides explicit person properties for flag evaluation.
	PersonProperties Properties
	// GroupProperties provides explicit group properties for flag evaluation.
	GroupProperties map[string]Properties
	// PersonPropertyKeysKnownAbsent lists person property keys known to be absent.
	// See FeatureFlagPayload.PersonPropertyKeysKnownAbsent. A list over the limit is
	// logged as an error, and the event is sent without $feature/<key> properties
	// and with an empty $active_feature_flags.
	PersonPropertyKeysKnownAbsent []string
	// GroupPropertyKeysKnownAbsent lists, per group type, group property keys known to be absent.
	// See FeatureFlagPayload.GroupPropertyKeysKnownAbsent. An over-limit list is handled
	// like PersonPropertyKeysKnownAbsent.
	GroupPropertyKeysKnownAbsent map[string][]string
}

// ShouldSend reports true when opts is non-nil.
func (opts *SendFeatureFlagsOptions) ShouldSend() bool {
	return opts != nil
}

// GetOptions returns opts so Capture can pass the options to feature flag evaluation.
func (opts *SendFeatureFlagsOptions) GetOptions() *SendFeatureFlagsOptions {
	return opts
}

// SendFeatureFlagsBool wraps a boolean value to implement SendFeatureFlagsValue.
type SendFeatureFlagsBool bool

// ShouldSend reports the wrapped boolean value.
func (b SendFeatureFlagsBool) ShouldSend() bool {
	return bool(b)
}

// GetOptions returns nil because SendFeatureFlagsBool has no additional options.
func (b SendFeatureFlagsBool) GetOptions() *SendFeatureFlagsOptions {
	return nil
}

// SendFeatureFlags converts enabled into a legacy Capture.SendFeatureFlags value.
// Deprecated: Prefer Client.EvaluateFlags and Capture.Flags.
func SendFeatureFlags(enabled bool) SendFeatureFlagsValue {
	return SendFeatureFlagsBool(enabled)
}

// SendFeatureFlagsWithOptions wraps legacy feature flag capture options.
// Deprecated: Prefer Client.EvaluateFlags and Capture.Flags.
func SendFeatureFlagsWithOptions(opts *SendFeatureFlagsOptions) SendFeatureFlagsValue {
	return opts
}

// Helper functions to work with SendFeatureFlags interface
func (c *Capture) shouldSendFeatureFlags() bool {
	if c.SendFeatureFlags == nil {
		return false
	}
	return c.SendFeatureFlags.ShouldSend()
}

func (c *Capture) getFeatureFlagsOptions() *SendFeatureFlagsOptions {
	if c.SendFeatureFlags == nil {
		return nil
	}
	return c.SendFeatureFlags.GetOptions()
}

var _ Message = (*Capture)(nil)

// Capture represents a custom event to send to PostHog.
// Enqueue validates Event and DistinctId (or obtains DistinctId from request context),
// fills Type, Uuid, and Timestamp, fills request-context and default properties and
// options the event left unset, runs Config.BeforeSend, and queues the event for a
// future batch upload.
//
// Events with a DistinctId create or update person profiles by default unless
// process_person_profile is set to false on Options, RequestContext.Options, or
// Config.DefaultEventOptions. For identify-style events ($identify,
// $create_alias, $merge_dangerously, $groupidentify, $set, and $set_once) with
// a caller or request-context DistinctId, RequestContext and Config defaults
// are ignored, so set process_person_profile on the event's own Options instead.
// Event names and distinct IDs over 200 UTF-8 bytes are dropped by PostHog and
// reported as *CaptureEventError.
//
//	// Capture with person properties and groups
//	_ = client.Enqueue(posthog.Capture{
//		DistinctId: "user_123",
//		Event:      "movie_played",
//		Properties: posthog.NewProperties().
//			Set("movie_id", "123").
//			Set("$set", map[string]interface{}{"name": "Max Hedgehog"}).
//			Set("$set_once", map[string]interface{}{"initial_url": "/blog"}),
//		Groups: posthog.NewGroups().Set("company", "acme"),
//	})
//
//	// Personless event for a known user
//	_ = client.Enqueue(posthog.Capture{
//		DistinctId: "user_123",
//		Event:      "background_job",
//		Options:    posthog.NewOptions().Set("process_person_profile", false),
//	})
//
//	// Backend-only pageview
//	_ = client.Enqueue(posthog.Capture{
//		DistinctId: "user_123",
//		Event:      "$pageview",
//		Properties: posthog.NewProperties().Set("$current_url", "https://example.com/pricing"),
//	})
type Capture struct {
	// Type is reserved for SDK serialization and is overwritten by Enqueue.
	// Deprecated: PostHog ignores the top-level type field on capture events. Use Event for
	// the captured event name.
	Type string
	// Uuid is an optional event UUID. If empty, Enqueue generates a random UUID.
	// If set, it must be a valid UUID; invalid values are replaced with a generated UUID.
	// Set it only when you need idempotency, for example to prevent duplicate events.
	Uuid string
	// DistinctId identifies the user or entity that performed Event (200 UTF-8 bytes or fewer).
	// When using EnqueueWithContext, an empty or whitespace-only value inherits
	// from RequestContext, or generates a personless UUIDv7. Without a request
	// context, Enqueue rejects empty or whitespace-only values with FieldError.
	DistinctId string
	// Event is the event name to capture (non-empty, 200 UTF-8 bytes or fewer).
	Event string
	// Timestamp is the event timestamp. UTC is preferred; non-UTC values are
	// converted to the equivalent UTC instant. If zero, Enqueue uses the current time.
	Timestamp time.Time
	// Properties are event properties. They win over request-context properties
	// and Config.DefaultEventProperties, which fill in before BeforeSend only for
	// keys missing here. A key with a nil value blocks the fill. $set, $set_once,
	// $groups and $group_set fill one level deep when both values are maps.
	Properties Properties
	// Groups associates the event with group analytics groups. They win key by
	// key over a $groups map in Properties.
	Groups Groups
	// Options are per-event capture options, sent unchanged. See Options. They
	// win over request-context options, Config.DefaultEventOptions and the
	// personless default, which fill in before BeforeSend only for options
	// missing or nil here. An identify-style Event, such as $identify,
	// defaults process_person_profile to true; see Options.
	Options Options
	// SendFeatureFlags requests legacy feature flag enrichment on this event.
	// Deprecated: Prefer Client.EvaluateFlags and pass the returned snapshot via Flags.
	// Flags writes the canonical $feature/<key> and $active_feature_flags properties.
	SendFeatureFlags SendFeatureFlagsValue
	// Flags, when set, attaches $feature/<key> and $active_feature_flags
	// properties from a snapshot returned by Client.EvaluateFlags. It is
	// preferred over SendFeatureFlags: the snapshot guarantees the event
	// carries the exact values the application branched on and avoids a
	// hidden /flags request on every capture. Flags takes precedence when
	// both are set.
	Flags *FeatureFlagEvaluations
	// IsServer reports whether the event sets $is_server. Enqueue sets it from
	// Config.GetIsServer, then from the $is_server value left after BeforeSend.
	// To change $is_server, set the property.
	IsServer bool
	// minimalFlagCalledEvent marks a $feature_flag_called event for the minimal
	// shape: Enqueue keeps only the allowlisted properties before BeforeSend. It is set only when the server enabled
	// minimal_flag_called_events and the flag has no linked experiment. This is
	// the resolved per-event decision (shouldMinimizeFlagCalledEvent's output),
	// distinct from the plural minimalFlagCalledEvents gate that decision reads.
	minimalFlagCalledEvent bool
}

func (msg Capture) internal() {
	panic(unimplementedError)
}

// Validate checks that the capture message has a non-empty Event and DistinctId.
func (msg Capture) Validate() error {
	return validateRequiredStringFields("posthog.Capture", requiredStringField{name: "Event", value: msg.Event}, requiredStringField{name: "DistinctId", value: msg.DistinctId})
}

func validateCaptureEvent(msg Capture) error {
	return validateRequiredStringFields("posthog.Capture", requiredStringField{name: "Event", value: msg.Event})
}

// CaptureInApi is the wire-format payload produced from a Capture message.
type CaptureInApi struct {
	// Type is the legacy message discriminator retained for callbacks.
	// Deprecated: PostHog ignores this top-level field for capture events, so it
	// is no longer serialized. Use Event for the captured event name.
	Type string `json:"-"`
	// Uuid is the valid event UUID sent to the batch API.
	Uuid string `json:"uuid"`
	// Library is the $lib the event is stored with, for callbacks. It is not
	// serialized: the wire carries $lib in Properties.
	Library string `json:"-"`
	// LibraryVersion is the $lib_version the event is stored with, for
	// callbacks. It is not serialized: the wire carries $lib_version in
	// Properties.
	LibraryVersion string `json:"-"`
	// Timestamp is the event timestamp sent to the batch API in UTC.
	Timestamp time.Time `json:"timestamp"`

	// DistinctId identifies the user or entity for the event.
	DistinctId string `json:"distinct_id"`
	// Event is the captured event name.
	Event string `json:"event"`
	// Properties contains event, SDK, system, group, and feature flag properties.
	Properties Properties `json:"properties"`
	// SendFeatureFlags carries the legacy send_feature_flags value for callbacks.
	// Deprecated: PostHog ignores this top-level field, so it is no longer
	// serialized. Use Capture.Flags to send the canonical $feature/<key> and
	// $active_feature_flags properties.
	SendFeatureFlags SendFeatureFlagsValue `json:"-"`
}

// Ingestion inputs that PostHog's cookieless processing reads.
const (
	propertyRawUserAgent    = "$raw_user_agent"
	propertyHost            = "$host"
	propertyTimezone        = "$timezone"
	propertyCookielessExtra = "$cookieless_extra"
)

// Session-attribution properties that web analytics reads from the first event
// of a session.
const (
	propertyReferringDomain = "$referring_domain"
	propertyUTMSource       = "utm_source"
	propertyUTMMedium       = "utm_medium"
	propertyUTMCampaign     = "utm_campaign"
	propertyUTMContent      = "utm_content"
	propertyUTMTerm         = "utm_term"
	propertyGadSource       = "gad_source"
	propertyMcCid           = "mc_cid"
	propertyGclid           = "gclid"
	propertyFbclid          = "fbclid"
)

// minimalFlagCalledEventAllowlist lists the only event properties kept on a
// minimal $feature_flag_called event, per the cross-SDK contract. Everything
// else is stripped before BeforeSend, including Config.DefaultEventProperties
// and the request properties $current_url, $request_method, $request_path,
// and $user_agent. The hook sees the minimal shape. The SDK sends the
// properties that the hook adds.
// $geoip_disable is kept because, like $process_person_profile, it is a
// processing-control sentinel: stripping it would silently re-enable GeoIP
// enrichment for events from clients that disabled it. $session_id,
// $window_id, and $device_id are linkage identifiers the contract preserves.
// $is_server is kept so server-event classification still works. System
// context ($os, $os_version, $os_distro, $go_version) is kept because those
// are cheap, low-cardinality dimensions for platform/runtime breakdowns on
// flag-call debugging. $lib and $lib_version are the SDK identity every
// event carries.
var minimalFlagCalledEventAllowlist = []string{
	"$feature_flag",
	"$feature_flag_response",
	"$feature_flag_has_experiment",
	"$feature_flag_id",
	"$feature_flag_version",
	"$feature_flag_reason",
	"$feature_flag_request_id",
	"$feature_flag_evaluated_at",
	"$feature_flag_error",
	"locally_evaluated",
	// $groups is listed for cross-SDK contract parity even though it currently
	// has no effect here: APIfy/apifyEvent set it from Capture.Groups after
	// this allowlist runs, not from a raw "$groups" key in Properties.
	"$groups",
	propertyProcessPersonProfile,
	// The other legacy option properties survive so buildEvent can still move
	// them into options.
	propertyCookielessMode,
	propertyIgnoreSentAt,
	propertyProductTourId,
	propertyGeoipDisable,
	// Ingestion inputs stay without a cookieless-mode check, because cookieless
	// mode can also come from an option or from BeforeSend. Ingestion fills $ip
	// from the capture request only when the event has none. That request
	// comes from the app's server, not from the visitor. In cookieless mode,
	// ingestion hashes these values into the distinct id and session id. It
	// drops a cookieless event that lacks $raw_user_agent, $ip, or $host.
	propertyIP,
	propertyRawUserAgent,
	propertyHost,
	propertyTimezone,
	propertyCookielessExtra,
	// Session attribution stays because web analytics reads a session's
	// campaign and channel values from the first event of the session, and a
	// minimized flag call can be that event. Stripping these would null out
	// the attribution of the whole session. The full $referrer is not kept:
	// only $referring_domain and the bare campaign and click-id keys.
	propertyReferringDomain,
	propertyUTMSource,
	propertyUTMMedium,
	propertyUTMCampaign,
	propertyUTMContent,
	propertyUTMTerm,
	propertyGadSource,
	propertyMcCid,
	propertyGclid,
	propertyFbclid,
	propertyIsServer,
	propertySessionID,
	propertyWindowID,
	"$device_id",
	"$os",
	"$os_version",
	"$os_distro",
	"$go_version",
	propertyLib,
	propertyLibVersion,
}

// minimalFlagCalledEventProperties builds a fresh property set containing only
// the allowlisted minimal $feature_flag_called properties present in props.
func minimalFlagCalledEventProperties(props Properties) Properties {
	minimal := NewProperties()
	for _, key := range minimalFlagCalledEventAllowlist {
		if value, ok := props[key]; ok {
			minimal[key] = value
		}
	}
	return minimal
}

// shouldMinimizeFlagCalledEvent reports whether a $feature_flag_called event
// should use the minimal shape: the server-controlled gate must be on and the
// flag must be known to have no linked experiment. Any missing signal keeps
// the full event shape.
func shouldMinimizeFlagCalledEvent(minimalFlagCalledEvents bool, hasExperiment *bool) bool {
	return minimalFlagCalledEvents && hasExperiment != nil && !*hasExperiment
}

// APIfy converts a Capture message into the PostHog batch API representation.
func (msg Capture) APIfy() APIMessage {
	myProperties := Properties{}.
		Merge(msg.Properties)
	library, libraryVersion := fillSDKLib(myProperties)

	if msg.IsServer {
		myProperties.Set("$is_server", true)
	}

	if msg.Groups != nil {
		myProperties.Set("$groups", mergeOverNested(myProperties["$groups"], msg.Groups))
	}

	apified := CaptureInApi{
		Type:             msg.Type,
		Uuid:             msg.Uuid,
		Library:          library,
		LibraryVersion:   libraryVersion,
		Timestamp:        msg.Timestamp.UTC(),
		DistinctId:       msg.DistinctId,
		Event:            msg.Event,
		Properties:       myProperties,
		SendFeatureFlags: msg.SendFeatureFlags,
	}

	return apified
}
