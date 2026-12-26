package session

import (
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/text"
)

// The server sends Item.tag directly as Stack.NBTData. map_uuid, damage,
// map locking and the item's translated name do not distinguish locator maps.
func (h *ItemRegistryHandler) frameMap(item protocol.ItemInstance) mapStack {
	id := item.Stack.NetworkID
	entry, ok := h.items[int16(id)]
	if !ok || int32(entry.RuntimeID) != id || entry.Name != "minecraft:filled_map" || item.Stack.Count == 0 {
		return mapStack{}
	}
	flag, ok := item.Stack.NBTData["map_display_players"].(byte)
	return mapStack{id: item.StackNetworkID, filled: true, known: ok, locator: flag == 1}
}

type mapStack struct {
	id                     int32
	filled, known, locator bool
}

const (
	mainSlots  = 36
	cursorSlot = mainSlots + 1
)

// Only remember a bounded projection of server inventory. Never retain the
// player's NBT or use client predictions to write the cache. Guarded by h.mu.
type frameMaps [cursorSlot + 1]mapStack

func (m *frameMaps) window(windowID uint32) []mapStack {
	switch windowID {
	case protocol.WindowIDInventory:
		return m[:mainSlots]
	case protocol.WindowIDOffHand:
		return m[mainSlots:cursorSlot]
	case protocol.WindowIDUI:
		return m[cursorSlot:] // slot zero holds the item on the cursor
	}
	return nil
}

// A successful stack response has IDs but no NBT. Resolve moves and swaps
// from the pre-response snapshot. New stacks have unknown flags until sync.
func (m *frameMaps) move(response protocol.ItemStackResponse, uniqueIDs bool) {
	if response.Status != protocol.ItemStackResponseStatusOK {
		return
	}
	before := *m
	for _, c := range response.ContainerInfo {
		var slots []mapStack
		switch c.Container.ContainerID {
		case protocol.ContainerHotBar, protocol.ContainerInventory, protocol.ContainerCombinedHotBarAndInventory:
			slots = m[:mainSlots]
		case protocol.ContainerOffhand:
			slots = m[mainSlots:cursorSlot]
		case protocol.ContainerCursor:
			slots = m[cursorSlot:]
		default:
			continue
		}
		for _, slot := range c.SlotInfo {
			if int(slot.Slot) >= len(slots) {
				continue
			}
			slots[slot.Slot] = mapStack{}
			if uniqueIDs && slot.Count > 0 && slot.StackNetworkID > 0 {
				for _, stack := range before {
					if stack.id == slot.StackNetworkID {
						slots[slot.Slot] = stack
						break
					}
				}
			}
		}
	}
}

func (h *ItemRegistryHandler) locatorInHand(data *protocol.UseItemTransactionData, uniqueIDs bool) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	held := h.frameMap(data.HeldItem)
	if !held.filled {
		return false
	}
	var stored mapStack
	switch {
	case data.Hand == protocol.HandSlotMainHand && data.HotBarSlot >= 0 && data.HotBarSlot < 9:
		stored = h.maps[data.HotBarSlot]
	case data.Hand == protocol.HandSlotOffHand:
		stored = h.maps[mainSlots]
	default:
		return held.locator
	}
	// A changed positive network ID can mean the client moved a different
	// map into this slot before we got the inventory update.
	if stored.known && (!uniqueIDs || data.HeldItem.StackNetworkID <= 0 || stored.id == data.HeldItem.StackNetworkID) {
		return stored.locator
	}
	return held.locator
}

func (s *Session) denyLocatorFrame(data *protocol.UseItemTransactionData, requestID int32) bool {
	if data.ActionType != protocol.UseItemActionClickBlock {
		return false
	}
	game := s.GameData()
	b, ok := blockByRuntimeID(data.BlockRuntimeID, game.UseBlockNetworkIDHashes)
	if !ok {
		return false
	}
	// Dragonfly registers both frame types with the map and photo bits
	// clear. Occupied map/photo states are distinct registry entries.
	if _, isFrame := b.(block.ItemFrame); !isFrame {
		return false
	}
	registry := s.handlers[packet.IDItemRegistry].(*ItemRegistryHandler)
	if !registry.locatorInHand(data, game.ServerAuthoritativeInventory) {
		return false
	}
	if requestID != 0 {
		s.WriteToClient(&packet.ItemStackResponse{Responses: []protocol.ItemStackResponse{{
			Status: protocol.ItemStackResponseStatusError, RequestID: requestID,
		}}})
	}
	// Only the client read loop calls this. Do not consume the claim cooldown.
	if now := time.Now(); !now.Before(s.nextFrameMessage) {
		s.nextFrameMessage = now.Add(2 * time.Second)
		s.Message(text.Colourf("<red>Use a map without player markers in item frames.</red>"))
	}
	return true
}
