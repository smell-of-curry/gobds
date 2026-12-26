package session

import (
	"sync"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ItemRegistryHandler ...
type ItemRegistryHandler struct {
	items map[int16]protocol.ItemEntry
	maps  frameMaps
	mu    sync.RWMutex
}

// Handle ...
func (h *ItemRegistryHandler) Handle(s *Session, pk packet.Packet, ctx *Context) error {
	if ctx.Val() != s.server {
		return nil
	}
	if pkt, ok := pk.(*packet.ItemRegistry); ok {
		h.SetItems(pkt.Items)
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch pkt := pk.(type) {
	case *packet.InventoryContent:
		slots := h.maps.window(pkt.WindowID)
		clear(slots)
		for i, item := range pkt.Content[:min(len(slots), len(pkt.Content))] {
			slots[i] = h.frameMap(item)
		}
	case *packet.InventorySlot:
		if slots := h.maps.window(pkt.WindowID); pkt.Slot < uint32(len(slots)) {
			slots[pkt.Slot] = h.frameMap(pkt.NewItem)
		}
	case *packet.ItemStackResponse:
		uniqueIDs := s.GameData().ServerAuthoritativeInventory
		for _, response := range pkt.Responses {
			h.maps.move(response, uniqueIDs)
		}
	}
	return nil
}

// SetItems replaces the registry contents. Sessions must seed this from the
// negotiated GameData: gophertunnel consumes the login-sequence ItemRegistry
// packet inside DoSpawn (exposing it only as GameData().Items), so it never
// reaches handlePacket — without seeding, held-item lookups always miss and
// the claim stick/shovel exemptions and item-drop denials silently no-op.
func (h *ItemRegistryHandler) SetItems(entries []protocol.ItemEntry) {
	items := make(map[int16]protocol.ItemEntry, len(entries))
	for _, item := range entries {
		items[item.RuntimeID] = item
	}
	h.mu.Lock()
	h.items = items
	h.maps = frameMaps{}
	h.mu.Unlock()
}

// Item returns the item registry entry for a runtime ID.
func (h *ItemRegistryHandler) Item(runtimeID int16) (protocol.ItemEntry, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	entry, ok := h.items[runtimeID]
	return entry, ok
}
