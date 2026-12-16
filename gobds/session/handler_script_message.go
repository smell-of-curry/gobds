package session

import (
	"context"
	"strconv"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/identity"
)

// ScriptMessageHandler handles fresh challenges after an addon reload. Only
// the upstream reader touches the assertion. Client messages are discarded.
type ScriptMessageHandler struct{ assertion identity.Assertion }

// Handle consumes identity messages. A live session has already completed
// client initialization, but a reload still requires a new verified assertion.
func (h *ScriptMessageHandler) Handle(s *Session, pk packet.Packet, ctx *Context) error {
	m := pk.(*packet.ScriptMessage)
	if !identity.Reserved(m.Identifier) {
		return nil
	}
	ctx.Cancel()
	if ctx.Val() != s.server || s.identityPublisher == nil {
		return nil
	}
	request, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	go func() {
		select {
		case <-s.close:
			cancel()
		case <-request.Done():
		}
	}()
	if identity.Matches(m, identity.VerifiedID, h.assertion) {
		return s.identityPublisher.Ready(request, h.assertion)
	}
	if m.Identifier != identity.MessageID {
		return nil
	}
	auth := s.client.IdentityData()
	a, ok := s.identityPublisher.Decode(m.Data, strconv.FormatInt(s.server.GameData().EntityUniqueID, 10), auth.DisplayName, auth.XUID, time.Now())
	if !ok {
		return nil
	}
	h.assertion = a
	return s.identityPublisher.Publish(request, a)
}
