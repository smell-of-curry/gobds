package gobds

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/session"
)

// A single upstream attempt owns its observer. No NetAddr, packet, message,
// payload or error is retained. Avoid Dialer.PacketFunc, which clones every
// received payload for the whole lifetime of a connection on this pin.
type privateDialKey struct{}
type privateDialProtocol struct {
	minecraft.Protocol
	seen          atomic.Uint32
	backendSounds *session.LevelSoundCounts
}

const (
	sawSettings uint32 = 1 << iota
	sawLogin
	sawPacks
	sawStack
	sawGame
	sawRegistry
	sawRadius
	sawSpawn
	sawDisconnect
	hiddenScreen
	dialEnded
	convertedRadiusRequest
)
const reasonShift = 16

// Only defined reasons in the pinned protocol. Preserve Unknown (0) and
// NoReason (40) separately. Holes and future values collapse to -1.
func boundedReason(reason int32) int32 {
	switch reason {
	case 24, 36, 39, 62, 66, 67, 69, 89, 109:
		return -1
	}
	if reason < packet.DisconnectReasonUnknown || reason > packet.DisconnectReasonBrokenData {
		return -1
	}
	return reason
}

func privateStage(pk packet.Packet) uint32 {
	switch v := pk.(type) {
	case *packet.NetworkSettings:
		return sawSettings
	case *packet.ResourcePacksInfo:
		return sawPacks
	case *packet.ResourcePackStack:
		return sawStack
	case *packet.StartGame:
		return sawGame
	case *packet.ItemRegistry:
		return sawRegistry
	case *packet.ChunkRadiusUpdated:
		return sawRadius
	case *packet.PlayStatus:
		switch v.Status {
		case packet.PlayStatusLoginSuccess:
			return sawLogin
		case packet.PlayStatusPlayerSpawn:
			return sawSpawn
		}
	case *packet.Disconnect:
		bits := sawDisconnect | uint32(boundedReason(v.Reason)+1)<<reasonShift
		if v.HideDisconnectionScreen {
			bits |= hiddenScreen
		}
		return bits
	}
	return 0
}

// Observe outbound conversion only. This cannot prove delivery to BDS.
func (p *privateDialProtocol) ConvertFromLatest(pk packet.Packet, c *minecraft.Conn) []packet.Packet {
	out := p.Protocol.ConvertFromLatest(pk, c)
	if _, ok := pk.(*packet.RequestChunkRadius); ok && len(out) > 0 {
		prior := p.seen.Load()
		for prior&(dialEnded|sawDisconnect) == 0 && !p.seen.CompareAndSwap(prior, prior|convertedRadiusRequest) {
			prior = p.seen.Load()
		}
	}
	return out
}

func (p *privateDialProtocol) ConvertToLatest(pk packet.Packet, c *minecraft.Conn) []packet.Packet {
	// Keep counting backend decodes after login. Replaying an already decoded
	// admission packet never passes through this hook a second time.
	if sound, ok := pk.(*packet.LevelSoundEvent); ok {
		p.backendSounds.Observe(sound)
	}
	// Decoding precedes state handling. A packet deferred before decoding
	// is invisible here. Freeze the first disconnect as a single atomic event.
	if prior := p.seen.Load(); prior&(dialEnded|sawDisconnect) == 0 {
		if flags := privateStage(pk); flags != 0 {
			for prior&(dialEnded|sawDisconnect) == 0 && !p.seen.CompareAndSwap(prior, prior|flags) {
				prior = p.seen.Load()
			}
		}
	}
	return p.Protocol.ConvertToLatest(pk, c)
}

type privateDialResult uint32

func (p *privateDialProtocol) finish() privateDialResult {
	return privateDialResult(p.seen.Swap(dialEnded))
}

func (r privateDialResult) stages() string {
	names := make([]string, 0, 8)
	for bit, name := range [...]string{"settings", "login", "packs", "stack", "game", "registry", "radius", "spawn"} {
		if r&(1<<bit) != 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ",")
}

func (r privateDialResult) logFailure(log *slog.Logger, outcome joinOutcome) {
	// The original transport error may contain a player-supplied message or
	// endpoint. Preserve classification but never pass it to the logger.
	kind := joinOutcomeNames[outcome]
	if outcome == joinBackendDialTimeout {
		kind = context.DeadlineExceeded.Error()
	}
	bits := uint32(r)
	if bits&sawDisconnect != 0 {
		log.Error("error dialing connection", "err", kind, "dial_decoded", r.stages(),
			"disconnect_reason", int32(bits>>reasonShift)-1, "disconnect_hidden", bits&hiddenScreen != 0,
			"radius_request_converted", bits&convertedRadiusRequest != 0)
		return
	}
	log.Error("error dialing connection", "err", kind, "dial_decoded", r.stages())
}
