package posthog

import (
	"time"
)

var _ Message = (*Identify)(nil)

// Identify represents an identify call that sets person properties for a user.
// Enqueue validates that DistinctId is non-blank, fills Type, Uuid, Timestamp,
// and DisableGeoIP, then sends the message as a $identify event.
//
// Use the same DistinctId your frontend passes to posthog.identify() so server
// events, session replays, error tracking, and flags link to one person. Prefer
// $set or $set_once on Capture when you only need to update person properties.
//
// Properties is sent directly as $set. Put event-level keys such as
// $anon_distinct_id or $set_once in EventProperties instead.
//
//	_ = client.Enqueue(posthog.Identify{
//		DistinctId: "user_123",
//		Properties: posthog.NewProperties().
//			Set("email", "john@example.com").
//			Set("plan", "pro"),
//	})
type Identify struct {
	// Type is reserved for SDK serialization and is overwritten by Enqueue.
	// Deprecated: this field is ignored by PostHog ingestion and is kept for backwards compatibility.
	Type string
	// Uuid is an optional event UUID. If empty, Enqueue generates a random UUID.
	// If set, it must be a valid UUID; invalid values are replaced with a generated UUID.
	Uuid string

	// DistinctId is the user distinct ID whose person profile should be updated.
	DistinctId string
	// Timestamp is the event timestamp. UTC is preferred; non-UTC values are
	// converted to the equivalent UTC instant. If zero, Enqueue uses the current time.
	Timestamp time.Time
	// Properties are sent as the $set person properties for DistinctId.
	Properties Properties
	// EventProperties are properties of the $identify event itself, not of the
	// person. Enqueue fills the keys they leave unset from the request context,
	// then from Config.DefaultEventProperties, before BeforeSend. A $set in them is merged
	// under Properties, which win key by key.
	EventProperties Properties
	// Options are per-event capture options, sent unchanged, except that
	// process_person_profile defaults to true. See Options.
	Options Options
	// DisableGeoIP reports whether the event sets $geoip_disable. Enqueue sets
	// it from Config.GetDisableGeoIP, then from the $geoip_disable value left
	// after BeforeSend. To change $geoip_disable, set the property.
	DisableGeoIP bool
	// IsServer reports whether the event sets $is_server. Enqueue sets it from
	// Config.GetIsServer, then from the $is_server value left after BeforeSend.
	// To change $is_server, set the property.
	IsServer bool
}

func (msg Identify) internal() {
	panic(unimplementedError)
}

// Validate checks that the identify message has a DistinctId.
func (msg Identify) Validate() error {
	return validateRequiredStringFields("posthog.Identify",
		requiredStringField{name: "DistinctId", value: msg.DistinctId},
	)
}

// IdentifyInApi is the wire-format payload produced from an Identify message.
type IdentifyInApi struct {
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

	// Event is always $identify for Identify messages.
	Event string `json:"event"`
	// DistinctId is the user distinct ID sent to PostHog.
	DistinctId string `json:"distinct_id"`
	// Properties contains SDK metadata and system context.
	Properties Properties `json:"properties"`
	// Set contains the person properties to update.
	Set Properties `json:"$set"`
}

// APIfy converts an Identify message into the PostHog batch API representation.
func (msg Identify) APIfy() APIMessage {
	myProperties := Properties{}

	if msg.IsServer {
		myProperties.Set("$is_server", true)
	}

	if msg.DisableGeoIP {
		myProperties.Set(propertyGeoipDisable, true)
	}

	myProperties.
		mergeDefaults(msg.EventProperties)
	library, libraryVersion := fillSDKLib(myProperties)

	apified := IdentifyInApi{
		Type:           msg.Type,
		Uuid:           msg.Uuid,
		Event:          "$identify",
		Library:        library,
		LibraryVersion: libraryVersion,
		Timestamp:      msg.Timestamp.UTC(),
		DistinctId:     msg.DistinctId,

		Properties: myProperties,
		Set:        msg.Properties,
	}

	return apified
}
