package posthog

import (
	"net/http"
	"strconv"

	json "github.com/goccy/go-json"
)

const (
	aiContentRemovalReasonProperty = "$ai_content_removal_reason"
	aiEventBytesBeforeRemovalProp  = "$ai_event_bytes_before_removal"
	aiContentRemovedForSize        = "event_too_large"

	// detailsAIEventTooBig is the Details capture gives a drop for an AI event
	// over its size cap.
	detailsAIEventTooBig = "ai_event_too_big"
)

// aiContentProperties are the properties that carry what the model was given
// and what it answered, the bulk of an AI event.
var aiContentProperties = []string{
	"$ai_input",
	"$ai_output",
	"$ai_output_choices",
	"$ai_input_state",
	"$ai_output_state",
	"$ai_tools",
}

// removeAIContent returns the serialized event without its AI content
// properties, recording why and how large its properties were. ok is false
// when the event has no content to remove or is not an event object.
func removeAIContent(event json.RawMessage) (stripped json.RawMessage, ok bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(event, &fields) != nil {
		return nil, false
	}
	var properties map[string]json.RawMessage
	if json.Unmarshal(fields["properties"], &properties) != nil {
		return nil, false
	}
	removed := false
	for _, key := range aiContentProperties {
		if _, present := properties[key]; present {
			delete(properties, key)
			removed = true
		}
	}
	if !removed {
		return nil, false
	}
	reason, _ := json.Marshal(aiContentRemovedForSize)
	properties[aiContentRemovalReasonProperty] = reason
	properties[aiEventBytesBeforeRemovalProp] = json.RawMessage(strconv.Itoa(len(fields["properties"])))
	var err error
	if fields["properties"], err = json.Marshal(properties); err != nil {
		return nil, false
	}
	stripped, err = json.Marshal(fields)
	return stripped, err == nil
}

// observeEventCapHeader learns from the PostHog-Max-Event-Bytes header of a
// response, whatever its status. A value that is not a decimal integer is
// ignored, as is a missing header.
func (c *client) observeEventCapHeader(l *lane, header http.Header) {
	if n, err := strconv.ParseUint(header.Get(aiMaxEventBytesHeader), 10, 63); err == nil {
		c.observeEventCap(l, int64(n))
	}
}

// observeEventCap learns the cap capture states for the token. A value outside
// the floor to the ceiling is ignored.
func (c *client) observeEventCap(l *lane, n int64) {
	if !l.cfg.learnsEventCap || n < aiLearnedCapFloor || n > aiEventCapCeiling {
		return
	}
	l.learnedCap.Store(n)
	if option := l.cfg.eventCapOption; int64(option) > n && l.capWarned.CompareAndSwap(false, true) {
		c.Warnf("%s: CaptureAIMaxEventBytes is %d bytes but this project's cap is %d; larger AI events lose their content", l.cfg.name, option, n)
	}
}

// resendWithoutContent answers a size refusal: the event's content is removed
// so it can be sent once more. It declines when the event was already resent
// for size, has no content to remove, or is still over the limit without it,
// leaving the refusal to stand.
func resendWithoutContent(l *lane, resent map[string]bool, uuid string, data json.RawMessage) (json.RawMessage, bool) {
	if !l.cfg.learnsEventCap || resent[uuid] {
		return nil, false
	}
	stripped, ok := removeAIContent(data)
	if !ok || len(stripped) > l.eventLimit() {
		return nil, false
	}
	resent[uuid] = true
	return stripped, true
}

// shrinkToLimit removes the content of a prepared AI event that exceeds the
// lane's limit. fits reports whether the result is within it; an event that
// does not fit is reported as dropped. stripped reports that content was
// removed from an event that fits, for the caller to log in aggregate.
func (c *client) shrinkToLimit(l *lane, p preparedMessage) (_ preparedMessage, fits, stripped bool) {
	limit := l.eventLimit()
	if limit == 0 || len(p.data) <= limit {
		return p, true, false
	}
	size := len(p.data)
	if l.cfg.learnsEventCap {
		if data, ok := removeAIContent(p.data); ok {
			if len(data) <= limit {
				p.data = data
				return p, true, true
			}
		}
	}
	c.Errorf("%s: event %q exceeds maximum size (%d > %d)", l.cfg.name, messageEventName(p.msg), size, limit)
	c.notifyLocalFailure(l, []APIMessage{p.msg}, ErrMessageTooBig)
	return p, false, false
}

// warnContentRemoved is the one line per batch for events sent without their
// AI content. It names the limit, never event content.
func (c *client) warnContentRemoved(l *lane, count int, reason string) {
	if count > 0 {
		c.Warnf("%s: %d event(s) sent without their AI content: %s", l.cfg.name, count, reason)
	}
}

// refitBatch sizes the events waiting in a batch against the lane's current
// limit, which a response may have lowered since they were queued. It returns
// how many events lost their content.
func (c *client) refitBatch(l *lane, b preparedBatch) (preparedBatch, int) {
	if !l.cfg.learnsEventCap {
		return b, 0
	}
	limit := l.eventLimit()
	over := false
	for _, data := range b.data {
		over = over || len(data) > limit
	}
	if !over {
		return b, 0
	}
	var kept preparedBatch
	removed := 0
	for i := range b.data {
		p, fits, stripped := c.shrinkToLimit(l, preparedMessage{data: b.data[i], msg: b.msgs[i], uuid: b.uuids[i]})
		if !fits {
			continue
		}
		if stripped {
			removed++
		}
		kept.data = append(kept.data, p.data)
		kept.msgs = append(kept.msgs, p.msg)
		kept.uuids = append(kept.uuids, p.uuid)
	}
	return kept, removed
}
