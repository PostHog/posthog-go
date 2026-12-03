package posthog

import (
	"fmt"
	"time"
)

// GroupIdentify creates or updates a group and its properties (requires Group Analytics).
// Enqueue validates Type and Key, fills Uuid, Timestamp, and DisableGeoIP, then
// sends the message as a $groupidentify event.
//
// Projects support up to 5 group types. Set "name" in Properties for the group's
// display name in PostHog, otherwise PostHog shows Key. If DistinctId is empty
// outside a RequestContext, the event uses "$<Type>_<Key>". Set DistinctId
// explicitly if "$<Type>_<Key>" exceeds 200 UTF-8 bytes. GroupIdentify never
// inherits RequestContext.SessionId.
//
//	_ = client.Enqueue(posthog.GroupIdentify{
//		Type: "company",
//		Key:  "acme-corp",
//		Properties: posthog.NewProperties().
//			Set("name", "Acme Corporation").
//			Set("plan", "enterprise"),
//	})
type GroupIdentify struct {
	// Type is the group type, such as "company" or "organization".
	Type string
	// Key is the group key or ID within the group type.
	Key string
	// Uuid is an optional event UUID. If empty, Enqueue generates a random UUID.
	// If set, it must be a valid UUID; invalid values are replaced with a generated UUID.
	Uuid string

	// DistinctId is the distinct ID the $groupidentify event is sent under. If
	// empty, Enqueue uses the request context's distinct ID, then
	// "$<Type>_<Key>".
	DistinctId string
	// Timestamp is the event timestamp. UTC is preferred; non-UTC values are
	// converted to the equivalent UTC instant. If zero, Enqueue uses the current time.
	Timestamp time.Time
	// Properties are sent as the $group_set properties for the group.
	Properties Properties
	// EventProperties are properties of the $groupidentify event itself, not of
	// the group. Enqueue fills the keys they leave unset from the request
	// context (except its session ID), then from Config.DefaultEventProperties,
	// before BeforeSend. A $group_set in them is
	// merged under Properties, which win key by key.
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

func (msg GroupIdentify) internal() {
	panic(unimplementedError)
}

// Validate checks that the group identify message has Type and Key set.
func (msg GroupIdentify) Validate() error {
	return validateRequiredStringFields("posthog.GroupIdentify", requiredStringField{name: "Type", value: msg.Type}, requiredStringField{name: "Key", value: msg.Key})
}

// GroupIdentifyInApi is the wire-format payload produced from a GroupIdentify message.
type GroupIdentifyInApi struct {
	// Uuid is the valid event UUID sent to the batch API.
	Uuid string `json:"uuid"`
	// Library is the $lib the event is stored with.
	Library string `json:"library"`
	// LibraryVersion is the $lib_version the event is stored with.
	LibraryVersion string `json:"library_version"`
	// Timestamp is the event timestamp sent to the batch API in UTC.
	Timestamp time.Time `json:"timestamp"`

	// Event is always $groupidentify for GroupIdentify messages.
	Event string `json:"event"`
	// DistinctId is the distinct ID the event is sent under.
	DistinctId string `json:"distinct_id"`
	// Properties contains SDK metadata, group identifiers, and $group_set properties.
	Properties Properties `json:"properties"`
}

// APIfy converts a GroupIdentify message into the PostHog batch API representation.
func (msg GroupIdentify) APIfy() APIMessage {
	myProperties := Properties{}.
		Set("$group_type", msg.Type).
		Set("$group_key", msg.Key)

	if msg.IsServer {
		myProperties.Set("$is_server", true)
	}

	if msg.DisableGeoIP {
		myProperties.Set(propertyGeoipDisable, true)
	}

	myProperties.
		mergeDefaults(msg.EventProperties)
	library, libraryVersion := fillSDKLib(myProperties)
	if _, exists := myProperties["$group_set"]; !exists || msg.Properties != nil {
		myProperties.Set("$group_set", mergeOverNested(myProperties["$group_set"], msg.Properties))
	}

	distinctId := msg.DistinctId
	if distinctId == "" {
		distinctId = groupDistinctID(msg.Type, msg.Key)
	}

	apified := GroupIdentifyInApi{
		Uuid:           msg.Uuid,
		Event:          "$groupidentify",
		Properties:     myProperties,
		DistinctId:     distinctId,
		Timestamp:      msg.Timestamp.UTC(),
		Library:        library,
		LibraryVersion: libraryVersion,
	}

	return apified
}

// groupDistinctID is the distinct ID of a $groupidentify event when neither the
// caller nor the request context gives one.
func groupDistinctID(groupType string, groupKey string) string {
	return fmt.Sprintf("$%s_%s", groupType, groupKey)
}
