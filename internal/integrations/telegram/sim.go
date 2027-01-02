package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The sim lane: a simulated atlas still notifies and still asks — but the
// channel is fake. Every Bot API call that would go over the wire answers from
// these fixtures instead, and notices land in the logs (the UI's log view is
// the simulation's inbox) instead of reaching a phone. Inbound is the other
// half of a channel: Run does not start in simulation, so the world is talked
// to through the web UI.

// simCall is the wire half of the sim lane: call() lands here, and the method
// answers with a canned result decoded into out the same way the real response
// would be.
func (b *Bot) simCall(ctx context.Context, method string, params any, out any) error {
	result := b.simResult(method, params)
	if out != nil && len(result) > 0 {
		return json.Unmarshal(result, out)
	}
	return nil
}

// simResult is the fixture table: the methods the sim lane actually exercises,
// and an empty result for everything else — a call the sim lane does not model
// answers nothing rather than failing loudly: honest, not hidden.
func (b *Bot) simResult(method string, params any) json.RawMessage {
	switch method {
	case "getMe":
		return json.RawMessage(`{"id":424242,"is_bot":true,"first_name":"Atlas","username":"atlas_sim"}`)
	case "getUpdates":
		return json.RawMessage(`[]`)
	case "getChat":
		return json.RawMessage(`{"id":1,"type":"private","first_name":"Simulated user","username":"simuser"}`)
	case "sendMessage", "sendPhoto", "sendDocument", "sendAudio", "sendVoice", "sendVideo", "sendAnimation", "sendSticker":
		return json.RawMessage(fmt.Sprintf(`{"message_id":%d,"date":%d,"chat":{"id":1,"type":"private"}}`,
			b.simMsgIDs.Add(1), time.Now().Unix()))
	default:
		return json.RawMessage(`{}`)
	}
}
