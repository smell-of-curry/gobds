package session

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

type mapConn struct {
	pingTestConn
	game minecraft.GameData
}

func (c *mapConn) GameData() minecraft.GameData { return c.game }

func frameSession(hashed bool) (*Session, *mapConn) {
	world.DefaultBlockRegistry.Finalize()
	game := minecraft.GameData{UseBlockNetworkIDHashes: hashed, ServerAuthoritativeInventory: true,
		Items: []protocol.ItemEntry{{Name: "minecraft:filled_map", RuntimeID: 423}, {Name: "minecraft:stick", RuntimeID: 20}}}
	client, server := &mapConn{game: game}, &mapConn{game: game}
	return (Config{Client: client, Server: server, DisablePingIndicator: true, Log: slog.Default()}).New(), client
}

func mapItem(id int32, flag any) protocol.ItemInstance {
	tags := map[string]any{"map_uuid": int64(1234)}
	if flag != nil {
		tags["map_display_players"] = flag
	}
	return protocol.ItemInstance{StackNetworkID: id, Stack: protocol.ItemStack{
		ItemType: protocol.ItemType{NetworkID: 423}, Count: 1, NBTData: tags}}
}

func frameUse(t *testing.T, s *Session, name string, occupied byte) protocol.UseItemTransactionData {
	t.Helper()
	registry := world.DefaultBlockRegistry
	b, ok := registry.BlockByName(name, map[string]any{"facing_direction": int32(1), "item_frame_map_bit": occupied, "item_frame_photo_bit": byte(0)})
	if !ok {
		t.Fatal("missing frame in registry")
	}
	id := registry.BlockRuntimeID(b)
	if s.GameData().UseBlockNetworkIDHashes {
		id, ok = registry.RuntimeIDToHash(id)
		if !ok {
			t.Fatal("missing frame hash")
		}
	}
	return protocol.UseItemTransactionData{ActionType: protocol.UseItemActionClickBlock, TriggerType: protocol.TriggerTypePlayerInput, BlockRuntimeID: id, BlockFace: 1, HeldItem: mapItem(11, byte(1))}
}

func framePacket(t *testing.T, s *Session, p packet.Packet, from Conn, want bool) {
	t.Helper()
	if send, err := s.handlePacket(p, from); err != nil || send != want {
		t.Fatalf("%T forward=%v want=%v err=%v", p, send, want, err)
	}
}

func frameWire(src, dst packet.Packet) {
	var b bytes.Buffer
	src.Marshal(protocol.NewWriter(&b, 0))
	dst.Marshal(protocol.NewReader(&b, 0, true))
}

func TestLocatorFramePacketRoutes(t *testing.T) {
	for _, hashed := range []bool{false, true} {
		for _, name := range []string{"minecraft:frame", "minecraft:glow_frame"} {
			t.Run(fmt.Sprintf("%s/hashed=%t", name, hashed), func(t *testing.T) {
				s, c := frameSession(hashed)
				use := frameUse(t, s, name, 0)
				var tx packet.InventoryTransaction
				frameWire(&packet.InventoryTransaction{TransactionData: &use, LegacyRequestID: -2}, &tx)
				framePacket(t, s, &tx, c, false)
				use.LegacyRequestID = -4
				flags := protocol.NewInputFlags(packet.InputFlagCount)
				flags.Set(packet.InputFlagPerformItemInteraction)
				flags.Set(packet.InputFlagPerformItemStackRequest)
				flags.Set(packet.InputFlagPerformBlockActions)
				var input packet.PlayerAuthInput
				frameWire(&packet.PlayerAuthInput{
					Tick: 20, Position: [3]float32{4, 70, 9}, InputData: flags, ItemInteractionData: protocol.Option(use),
					ItemStackRequest: protocol.Option(protocol.ItemStackRequest{RequestID: 55}),
					BlockActions:     protocol.Option([]protocol.PlayerBlockAction{{Action: protocol.PlayerActionStopBreak}}),
				}, &input)
				framePacket(t, s, &input, c, true)
				var out packet.PlayerAuthInput
				frameWire(&input, &out)
				if _, ok := out.ItemInteractionData.Value(); ok || out.InputData.Load(packet.InputFlagPerformItemInteraction) {
					t.Fatal("embedded item use survived")
				}
				req, _ := out.ItemStackRequest.Value()
				actions, _ := out.BlockActions.Value()
				if req.RequestID != 55 || len(actions) != 1 ||
					!out.InputData.Load(packet.InputFlagPerformItemStackRequest) ||
					!out.InputData.Load(packet.InputFlagPerformBlockActions) ||
					s.Position() != out.Position || out.Position[1] != 70 {
					t.Fatal("unrelated movement or action lost")
				}
				var messages int
				var rejected []int32
				for _, p := range c.written {
					switch v := p.(type) {
					case *packet.Text:
						if strings.Contains(v.Message, "player markers") {
							messages++
						}
					case *packet.ItemStackResponse:
						for _, r := range v.Responses {
							if r.Status == protocol.ItemStackResponseStatusError {
								rejected = append(rejected, r.RequestID)
							}
						}
					}
				}
				if messages != 1 || len(rejected) != 2 || rejected[0] != -2 || rejected[1] != -4 {
					t.Fatalf("messages=%d rejected=%v", messages, rejected)
				}
			})
		}
	}
}

func TestLocatorFrameNarrowScope(t *testing.T) {
	s, c := frameSession(true)
	base := frameUse(t, s, "minecraft:frame", 0)
	rotation := frameUse(t, s, "minecraft:glow_frame", 1)
	for _, change := range []func(*protocol.UseItemTransactionData){
		func(d *protocol.UseItemTransactionData) { d.HeldItem = mapItem(11, byte(0)) },
		func(d *protocol.UseItemTransactionData) { d.HeldItem = mapItem(11, nil) },
		func(d *protocol.UseItemTransactionData) { d.HeldItem = mapItem(11, int32(1)) },
		func(d *protocol.UseItemTransactionData) { d.HeldItem = mapItem(11, byte(2)) },
		func(d *protocol.UseItemTransactionData) { d.HeldItem.Stack.NetworkID = 20 },
		func(d *protocol.UseItemTransactionData) { d.HeldItem.Stack.NetworkID += 65536 },
		func(d *protocol.UseItemTransactionData) { d.HeldItem.Stack.Count = 0 },
		func(d *protocol.UseItemTransactionData) { d.ActionType = protocol.UseItemActionClickAir },
		func(d *protocol.UseItemTransactionData) { d.ActionType = protocol.UseItemActionBreakBlock },
		func(d *protocol.UseItemTransactionData) { d.BlockRuntimeID = 0xffffffff },
		func(d *protocol.UseItemTransactionData) { *d = rotation },
	} {
		use := base
		change(&use)
		framePacket(t, s, &packet.InventoryTransaction{TransactionData: &use}, c, true)
		input := &packet.PlayerAuthInput{Tick: 1, ItemInteractionData: protocol.Option(use), InputData: protocol.NewInputFlags(packet.InputFlagCount)}
		input.InputData.Set(packet.InputFlagPerformItemInteraction)
		framePacket(t, s, input, c, true)
		if _, ok := input.ItemInteractionData.Value(); !ok || !input.InputData.Load(packet.InputFlagPerformItemInteraction) {
			t.Fatal("unrelated interaction stripped")
		}
	}
	if len(c.written) != 0 {
		t.Fatal("unexpected feedback")
	}
}

func TestLocatorFrameServerInventory(t *testing.T) {
	s, c := frameSession(false)
	use := frameUse(t, s, "minecraft:frame", 0)
	click := func(deny bool) {
		t.Helper()
		framePacket(t, s, &packet.InventoryTransaction{TransactionData: &use}, c, !deny)
	}
	use.HeldItem = mapItem(11, nil)
	full := &packet.InventoryContent{Content: []protocol.ItemInstance{mapItem(11, byte(1)), mapItem(12, byte(0))}}
	framePacket(t, s, full, c, true)
	click(false) // client cannot seed the inventory observer
	framePacket(t, s, full, s.server, true)
	click(true)
	use.HeldItem = protocol.ItemInstance{}
	click(false) // a previous map in the slot must not eat an empty-hand click
	use.HeldItem = mapItem(11, nil)
	framePacket(t, s, &packet.InventorySlot{WindowID: 7, NewItem: mapItem(11, byte(0))}, s.server, true)
	click(true)
	framePacket(t, s, &packet.InventorySlot{NewItem: mapItem(11, byte(0))}, c, true)
	click(true)
	swap := &packet.ItemStackResponse{Responses: []protocol.ItemStackResponse{{ContainerInfo: []protocol.StackResponseContainerInfo{{
		Container: protocol.FullContainerName{ContainerID: protocol.ContainerCombinedHotBarAndInventory},
		SlotInfo:  []protocol.StackResponseSlotInfo{{Slot: 0, StackNetworkID: 12, Count: 1}, {Slot: 1, StackNetworkID: 11, Count: 1}},
	}}}}}
	swap.Responses[0].Status = protocol.ItemStackResponseStatusError
	framePacket(t, s, swap, s.server, true)
	click(true) // rejected move
	swap.Responses[0].Status = protocol.ItemStackResponseStatusOK
	framePacket(t, s, swap, s.server, true)
	use.HeldItem = mapItem(12, byte(1))
	click(false) // server's byte zero wins
	use.HotBarSlot = 1
	use.HeldItem = mapItem(11, nil)
	click(true)
	use.HeldItem = mapItem(17, byte(0))
	click(false) // different instance, stale slot
	framePacket(t, s, &packet.InventoryContent{}, s.server, true)
	use.HeldItem = mapItem(11, nil)
	click(false)
	framePacket(t, s, &packet.InventorySlot{WindowID: protocol.WindowIDOffHand, NewItem: mapItem(11, byte(1))}, s.server, true)
	click(false)
	use.Hand = protocol.HandSlotOffHand
	click(true)
	framePacket(t, s, &packet.ItemRegistry{Items: []protocol.ItemEntry{{Name: "minecraft:apple", RuntimeID: 423}}}, s.server, true)
	use.HeldItem = mapItem(11, byte(1))
	click(false)
}

func TestLocatorFrameCursorMove(t *testing.T) {
	s, c := frameSession(false)
	use := frameUse(t, s, "minecraft:glow_frame", 0)
	use.HeldItem = mapItem(11, nil)
	framePacket(t, s, &packet.InventorySlot{Slot: 21, NewItem: mapItem(11, byte(1))}, s.server, true)
	move := func(container, slot, count byte, id int32) protocol.StackResponseContainerInfo {
		return protocol.StackResponseContainerInfo{
			Container: protocol.FullContainerName{ContainerID: container},
			SlotInfo:  []protocol.StackResponseSlotInfo{{Slot: slot, Count: count, StackNetworkID: id}},
		}
	}
	framePacket(t, s, &packet.ItemStackResponse{Responses: []protocol.ItemStackResponse{
		{ContainerInfo: []protocol.StackResponseContainerInfo{
			move(protocol.ContainerInventory, 21, 0, 0), move(protocol.ContainerCursor, 0, 1, 11),
		}},
		{ContainerInfo: []protocol.StackResponseContainerInfo{
			move(protocol.ContainerCursor, 0, 0, 0), move(protocol.ContainerHotBar, 0, 1, 11),
		}},
	}}, s.server, true)
	framePacket(t, s, &packet.InventoryTransaction{TransactionData: &use}, c, false)
	framePacket(t, s, &packet.InventorySlot{Slot: 0}, s.server, true)
	framePacket(t, s, &packet.InventoryTransaction{TransactionData: &use}, c, true)
}
