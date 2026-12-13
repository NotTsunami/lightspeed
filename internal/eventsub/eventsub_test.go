package eventsub

import (
	"encoding/json"
	"testing"
)

func TestDispatchParsesFollow(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })

	payload := json.RawMessage(`{
		"subscription": {"type": "channel.follow"},
		"event": {"user_id": "123", "user_login": "viewer", "user_name": "Viewer"}
	}`)
	c.dispatch("channel.follow", payload)

	if got.Type != "channel.follow" || got.UserID != "123" || got.UserLogin != "viewer" {
		t.Fatalf("unexpected event: %+v", got)
	}
}

// TestDispatchParsesChatNotices reads the sub, resub and gift notices Twitch
// posts in chat. Only the object named by notice_type is set; the rest are
// null.
func TestDispatchParsesChatNotices(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })
	notice := func(fields string) {
		t.Helper()
		got = Event{}
		c.dispatch("channel.chat.notification", json.RawMessage(`{"event": {
			"broadcaster_user_id": "100", "message_id": "n1", "message": {"text": ""},
			"sub": null, "resub": null, "sub_gift": null, "community_sub_gift": null, `+fields+`}}`))
	}

	notice(`"chatter_user_id": "7", "chatter_user_login": "viewer", "chatter_user_name": "Viewer",
		"chatter_is_anonymous": false, "notice_type": "resub",
		"resub": {"cumulative_months": 14, "duration_months": 1, "sub_tier": "1000", "is_gift": false}`)
	if got.NoticeType != "resub" || got.UserID != "7" || got.UserName != "Viewer" || got.CumulativeMonths != 14 || got.Anonymous {
		t.Fatalf("resub notice: %+v", got)
	}

	notice(`"chatter_user_id": "8", "chatter_user_login": "gifter", "chatter_user_name": "Gifter",
		"chatter_is_anonymous": false, "notice_type": "sub_gift",
		"sub_gift": {"recipient_user_id": "9", "recipient_user_login": "lucky", "recipient_user_name": "Lucky",
			"community_gift_id": "cg1", "sub_tier": "1000", "duration_months": 1}`)
	if got.NoticeType != "sub_gift" || got.RecipientID != "9" || got.RecipientLogin != "lucky" || got.CommunityGiftID != "cg1" {
		t.Fatalf("sub_gift notice: %+v", got)
	}

	notice(`"chatter_user_id": null, "chatter_user_login": null, "chatter_user_name": null,
		"chatter_is_anonymous": true, "notice_type": "community_sub_gift",
		"community_sub_gift": {"id": "cg1", "total": 5, "sub_tier": "1000", "cumulative_total": null}`)
	if got.NoticeType != "community_sub_gift" || got.Total != 5 || !got.Anonymous || got.UserID != "" {
		t.Fatalf("community_sub_gift notice: %+v", got)
	}

	notice(`"chatter_user_id": "8", "chatter_user_login": "gifter", "chatter_user_name": "Gifter",
		"notice_type": "sub_gift",
		"sub_gift": {"recipient_user_id": "9", "recipient_user_login": "lucky", "community_gift_id": null}`)
	if got.CommunityGiftID != "" || got.RecipientID != "9" {
		t.Fatalf("a gift to one chosen viewer: %+v", got)
	}
}

func TestDispatchParsesRaid(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })

	payload := json.RawMessage(`{
		"event": {"from_broadcaster_user_login": "raider", "viewers": 42}
	}`)
	c.dispatch("channel.raid", payload)

	if got.FromBroadcasterLogin != "raider" || got.Viewers != 42 {
		t.Fatalf("unexpected raid event: %+v", got)
	}
}

func TestDispatchParsesChatMessage(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })

	payload := json.RawMessage(`{"event": {
		"broadcaster_user_id": "100", "chatter_user_id": "7", "chatter_user_login": "viewer",
		"chatter_user_name": "Viewer", "message_id": "abc",
		"message": {"text": "!points", "fragments": []},
		"badges": [{"set_id": "subscriber", "id": "12", "info": "14"}, {"set_id": "moderator", "id": "1", "info": ""}],
		"source_broadcaster_user_id": "200"
	}}`)
	c.dispatch("channel.chat.message", payload)

	if got.UserID != "7" || got.UserLogin != "viewer" || got.UserName != "Viewer" ||
		got.Message != "!points" || got.MessageID != "abc" || got.BroadcasterID != "100" ||
		got.SourceBroadcasterID != "200" || got.Badges["subscriber"] != 12 || got.Badges["moderator"] != 1 {
		t.Fatalf("unexpected chat event: %+v", got)
	}

	if got.Prose != "!points" {
		t.Fatalf("a message with no fragments should be all prose, got %q", got.Prose)
	}

	c.dispatch("channel.chat.message", json.RawMessage(`{"event": {"chatter_user_id": "7", "source_broadcaster_user_id": null}}`))
	if got.SourceBroadcasterID != "" {
		t.Fatalf("null source should be empty, got %q", got.SourceBroadcasterID)
	}
}

// TestProseLeavesOutEmotes: emotes, cheermotes and mentions are part of the
// message but not of its prose.
func TestProseLeavesOutEmotes(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })
	c.dispatch("channel.chat.message", json.RawMessage(`{"event": {"chatter_user_id": "7", "message": {
		"text": "LUL nice one @SOMEBODY Cheer100 PogChamp",
		"fragments": [
			{"type": "emote", "text": "LUL"}, {"type": "text", "text": " nice one "},
			{"type": "mention", "text": "@SOMEBODY"}, {"type": "text", "text": " "},
			{"type": "cheermote", "text": "Cheer100"}, {"type": "text", "text": " "},
			{"type": "emote", "text": "PogChamp"}]}}}`))
	if got.Message != "LUL nice one @SOMEBODY Cheer100 PogChamp" {
		t.Fatalf("message = %q", got.Message)
	}
	if got.Prose != " nice one   " {
		t.Fatalf("prose = %q, want only the text fragments", got.Prose)
	}

	c.dispatch("channel.chat.message", json.RawMessage(`{"event": {"chatter_user_id": "7", "message": {
		"text": "LUL LUL", "fragments": [{"type": "emote", "text": "LUL"}, {"type": "text", "text": " "}, {"type": "emote", "text": "LUL"}]}}}`))
	if got.Prose != " " {
		t.Fatalf("an all-emote message has prose %q, want none", got.Prose)
	}
}

// TestOnlyNotificationsReachTheHandler: a revocation is reported, not
// delivered, and housekeeping or unknown frames are ignored.
func TestOnlyNotificationsReachTheHandler(t *testing.T) {
	delivered := 0
	c := New("", nil, nil, func(Event) { delivered++ })
	frame := func(messageType, payload string) envelope {
		var env envelope
		env.Metadata.MessageType = messageType
		env.Metadata.SubscriptionType = "channel.follow"
		env.Payload = json.RawMessage(payload)
		return env
	}
	for _, env := range []envelope{
		frame("revocation", `{"subscription": {"status": "authorization_revoked"}}`),
		frame("session_keepalive", `{}`),
		frame("session_welcome", `{}`),
		frame("something_new", `{}`),
	} {
		c.handleFrame(env)
	}
	if delivered != 0 {
		t.Fatalf("%d non-notification frames reached the handler", delivered)
	}
	c.handleFrame(frame("notification", `{"event": {"user_id": "7"}}`))
	c.handleFrame(frame("notification", `not json`))
	if delivered != 1 {
		t.Fatalf("%d events delivered, want the one well-formed notification", delivered)
	}
}

// TestHandlerPanicIsContained: one bad event doesn't take the client down.
func TestHandlerPanicIsContained(t *testing.T) {
	calls := 0
	c := New("", nil, nil, func(Event) {
		calls++
		if calls == 1 {
			panic("boom")
		}
	})
	payload := json.RawMessage(`{"event": {"user_id": "7"}}`)
	c.dispatch("channel.follow", payload)
	c.dispatch("channel.follow", payload)
	if calls != 2 {
		t.Fatalf("the handler ran %d times, want it to keep running after a panic", calls)
	}
}
