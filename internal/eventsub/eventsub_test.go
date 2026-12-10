package eventsub

import (
	"encoding/json"
	"testing"
)

func TestDispatchParsesSubscribe(t *testing.T) {
	var got Event
	c := New("", nil, nil, func(ev Event) { got = ev })

	payload := json.RawMessage(`{
		"subscription": {"type": "channel.subscribe"},
		"event": {"user_id": "123", "user_login": "viewer", "user_name": "Viewer"}
	}`)
	c.dispatch("channel.subscribe", payload)

	if got.Type != "channel.subscribe" || got.UserID != "123" || got.UserLogin != "viewer" {
		t.Fatalf("unexpected event: %+v", got)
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

	c.dispatch("channel.chat.message", json.RawMessage(`{"event": {"chatter_user_id": "7", "source_broadcaster_user_id": null}}`))
	if got.SourceBroadcasterID != "" {
		t.Fatalf("null source should be empty, got %q", got.SourceBroadcasterID)
	}
}
