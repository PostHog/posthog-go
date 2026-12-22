package posthog

import (
	"fmt"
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

// contentRemoval describes an event whose AI content was removed to fit the
// limit, for the warning logged once it is sent.
type contentRemoval struct {
	event  string
	before int
	after  int
	// limit is zero when capture refused the event without stating one.
	limit int
}

// warnContentRemoved logs one line for an event sent without its AI content.
// It names the event and its sizes, never its content, which may hold
// unredacted prompts and media.
func (c *client) warnContentRemoved(l *lane, r *contentRemoval) {
	c.Warnf("%s: event %q (%d bytes) exceeds the %d byte limit, sending it without its AI content (%d bytes)", l.cfg.name, r.event, r.before, r.limit, r.after)
}

// warnResentWithoutContent is warnContentRemoved for an event capture refused
// for size, which may not have stated its limit.
func (c *client) warnResentWithoutContent(l *lane, r *contentRemoval) {
	limit := "not reported"
	if r.limit > 0 {
		limit = fmt.Sprintf("%d bytes", r.limit)
	}
	c.Warnf("%s: capture refused event %q (%d bytes) as too large (limit: %s), resending it without its AI content (%d bytes)", l.cfg.name, r.event, r.before, limit, r.after)
}

// resendWithoutContent answers a size refusal: the event's content is removed
// so it can be sent once more. It declines when the event was already resent
// for size, has no content to remove, or is still over the limit without it,
// leaving the refusal to stand. statedLimit is the limit capture gave with the
// refusal, zero when it gave none.
func (c *client) resendWithoutContent(l *lane, resent map[string]bool, uuid string, msg APIMessage, data json.RawMessage, statedLimit int) (json.RawMessage, bool) {
	if !l.cfg.learnsEventCap || resent[uuid] {
		return nil, false
	}
	stripped, ok := removeAIContent(data)
	if !ok || len(stripped) > l.eventLimit() {
		return nil, false
	}
	resent[uuid] = true
	c.warnResentWithoutContent(l, &contentRemoval{event: messageEventName(msg), before: len(data), after: len(stripped), limit: statedLimit})
	return stripped, true
}

// shrinkToLimit removes the content of a prepared AI event that exceeds the
// lane's limit, recording the removal on the event. fits reports whether the
// result is within the limit; an event that does not fit is reported as
// dropped.
func (c *client) shrinkToLimit(l *lane, p preparedMessage) (_ preparedMessage, fits bool) {
	limit := l.eventLimit()
	if limit == 0 || len(p.data) <= limit {
		return p, true
	}
	size := len(p.data)
	if l.cfg.learnsEventCap {
		if data, ok := removeAIContent(p.data); ok {
			if len(data) <= limit {
				p.data = data
				p.removal = &contentRemoval{event: messageEventName(p.msg), before: size, after: len(data), limit: limit}
				return p, true
			}
		}
	}
	c.Errorf("%s: event %q exceeds maximum size (%d > %d)", l.cfg.name, messageEventName(p.msg), size, limit)
	c.notifyLocalFailure(l, []APIMessage{p.msg}, ErrMessageTooBig)
	return p, false
}

// refitBatch sizes the events waiting in a batch against the lane's current
// limit, which a response may have lowered since they were queued.
func (c *client) refitBatch(l *lane, b preparedBatch) preparedBatch {
	if !l.cfg.learnsEventCap {
		return b
	}
	limit := l.eventLimit()
	over := false
	for _, data := range b.data {
		over = over || len(data) > limit
	}
	if !over {
		return b
	}
	var kept preparedBatch
	for i := range b.data {
		p, fits := c.shrinkToLimit(l, b.message(i))
		if fits {
			kept.add(p)
		}
	}
	return kept
}
