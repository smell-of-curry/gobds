package identity

import (
	"encoding/json"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

const (
	// VerifiedID acknowledges that this backend accepted the verified XUID.
	VerifiedID = "engine:identity_verified"
	// AdmittedID confirms account load and moderation completed after client spawn.
	AdmittedID = "engine:identity_admitted"
)

// Reserved messages are never forwarded in either direction.
func Reserved(id string) bool {
	return id == MessageID || id == VerifiedID || id == AdmittedID
}

// Matches requires an acknowledgement for this exact verified exchange.
func Matches(msg *packet.ScriptMessage, id string, a Assertion) bool {
	if msg.Identifier != id || a.Nonce == "" || len(msg.Data) > 2048 {
		return false
	}
	var ack struct {
		SessionID string `json:"sessionId"`
		Nonce     string `json:"nonce"`
	}
	return json.Unmarshal(msg.Data, &ack) == nil && ack.SessionID == a.SessionID && ack.Nonce == a.Nonce
}
