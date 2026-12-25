package gobds

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/color"
	"log/slog"
	"strings"
	"testing"
	"unsafe"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestAdmissionMixedReplay(t *testing.T) {
	// Mix movement with barriers, chunk data, UI and other script traffic.
	// These must all survive, including intermediate deltas for a single ID.
	var q pendingConn
	var want []packet.Packet
	enqueue := func(pk packet.Packet) {
		t.Helper()
		if err := q.hold(pk); err != nil {
			t.Fatal(err)
		}
		want = append(want, pk)
	}
	enqueue(&packet.LevelChunk{RawPayload: make([]byte, 1<<20)})
	for i := range pendingMoves {
		if i == prefixPage-2 {
			// Split an entity lifetime boundary across replay pages.
			enqueue(&packet.RemoveActor{EntityUniqueID: 7})
			enqueue(&packet.AddActor{EntityRuntimeID: 7, EntityUniqueID: 7, EntityType: "minecraft:chicken"})
		}
		if i%1024 == 512 {
			enqueue(&packet.ScriptMessage{Identifier: "test:public", Data: []byte("ordinary message")})
			enqueue(&packet.Text{TextType: packet.TextTypeRaw, Message: "notice"})
			enqueue(&packet.RemoveActor{EntityUniqueID: 7})
		}
		enqueue(&packet.MoveActorDelta{EntityRuntimeID: 7, PositionX: protocol.Option(float32(i))})
	}
	flushes := 0
	q.flush = func() error { flushes++; return nil }
	for i, pk := range want {
		got, err := q.ReadPacket()
		if err != nil || pk != got {
			t.Fatalf("prefix item %d: %T, %v", i, got, err)
		}
	}
	if len(q.prefix) != 0 || flushes != (len(want)-1)/prefixPage {
		t.Fatalf("drain left %d pages or flushed %d batches", len(q.prefix), flushes)
	}
}

func TestAdmissionMoveBudget(t *testing.T) {
	// Include the interface slot in each estimate. Variable-length packets
	// must never be admitted through the fixed-size allowance.
	for _, n := range []uintptr{unsafe.Sizeof(packet.MoveActorDelta{}), unsafe.Sizeof(packet.MoveActorAbsolute{})} {
		if n+unsafe.Sizeof(packet.Packet(nil)) > moveStorage {
			t.Fatalf("movement object is now %d bytes", n)
		}
	}
	m := &packet.MoveActorDelta{EntityRuntimeID: 1}
	var q pendingConn
	for range maxTotalPrefix {
		if err := q.hold(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.hold(m); !errors.Is(err, errBacklogFull) || q.limit != "total_packets" || q.held != maxTotalPrefix {
		t.Fatalf("missing total cap: %v, %q, %d", err, q.limit, q.held)
	}
	near := &pendingConn{size: maxPrefixBytes - moveStorage}
	if err := near.hold(m); !errors.Is(err, errBacklogFull) || near.limit != "move_storage" || near.held != 0 {
		t.Fatalf("missing storage cap: %v", err)
	}
}

func TestAdmissionOrdinaryStorageAndAggregateDiagnostics(t *testing.T) {
	q := &pendingConn{}
	msg := &packet.Text{TextType: packet.TextTypeRaw, Message: "unlogged-payload"}
	for range ordinaryAllowance {
		if err := q.hold(msg); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.hold(&packet.MoveActorAbsolute{}); err != nil {
		t.Fatal(err)
	}
	if q.extra != 0 {
		t.Fatal("charged ordinary packets before crossing the original allowance")
	}
	if err := q.hold(msg); err != nil || q.extra == 0 {
		t.Fatalf("did not extend the ordinary prefix: %v", err)
	}
	q.size = maxPrefixBytes - moveStorage - byteCount(q.extra)
	if err := q.hold(msg); !errors.Is(err, errBacklogFull) || q.limit != "decoded_storage" || q.held != ordinaryAllowance+2 {
		t.Fatalf("missing decoded storage cap: %v", err)
	}
	var b bytes.Buffer
	q.logBacklog(slog.New(slog.NewJSONHandler(&b, nil)))
	if strings.Contains(b.String(), msg.Message) || !strings.Contains(b.String(), `"limit":"decoded_storage"`) || !strings.Contains(b.String(), `"top_count":32770`) {
		t.Fatalf("unsafe or incomplete backlog log: %s", b.String())
	}
}

func TestAdmissionReplayFlushFailure(t *testing.T) {
	q := &pendingConn{}
	for range prefixPage + 1 {
		if err := q.hold(&packet.MoveActorAbsolute{}); err != nil {
			t.Fatal(err)
		}
	}
	failed := errors.New("client gone")
	q.flush = func() error { return failed }
	for range prefixPage {
		if _, err := q.ReadPacket(); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if pk, err := q.ReadPacket(); pk != nil || !errors.Is(err, failed) {
			t.Fatalf("unexpected continuation: %v, %v", pk, err)
		}
		if q.prefix != nil || q.counts != nil || q.flush != nil {
			t.Fatal("failed replay retained queue or connection callback")
		}
	}
}

func TestAdmissionDecodedStorage(t *testing.T) {
	emptyMap := decodedStorage(&packet.ClientBoundMapItemData{})
	without := &packet.ClientBoundMapItemData{Pixels: protocol.Option([]color.RGBA(nil))}
	if got := decodedStorage(without); got != emptyMap {
		t.Fatalf("nil optional payload cost %d, want %d", got, emptyMap)
	}
	// Spare capacity still pins the array. Check references within an
	// optional struct slice and within a dynamic metadata map as well.
	with := &packet.ClientBoundMapItemData{
		Pixels:      protocol.Option(make([]color.RGBA, 1, 16384)),
		Decorations: protocol.Option([]protocol.MapDecoration{{Label: strings.Repeat("a", 32768)}}),
	}
	if decodedStorage(with)-emptyMap < 4*16384+32768 {
		t.Fatal("undercharged map capacity or decoration string")
	}
	list := &packet.PlayerList{Entries: []protocol.PlayerListEntry{{Skin: protocol.Skin{
		SkinImageWidth: 128, SkinImageHeight: 128, SkinData: make([]byte, 128*128*4),
	}}}}
	if decodedStorage(list) < 128*128*4 {
		t.Fatal("undercharged skin in player list")
	}
	meta := &packet.SetActorData{EntityMetadata: protocol.EntityMetadata{1: strings.Repeat("a", 8192)}}
	if decodedStorage(meta) < 8192 {
		t.Fatal("undercharged nested metadata")
	}

	var deep any = 1
	for range 70 {
		deep = []any{deep}
	}
	if decodedStorage(&packet.SetActorData{EntityMetadata: protocol.EntityMetadata{1: deep}}) <= maxPrefixBytes {
		t.Fatal("accepted unbounded metadata recursion")
	}

	// The first packet beyond the fast path has a tiny body but retains a
	// large decoded array. Deny it without changing the accepted prefix.
	q := &pendingConn{held: ordinaryAllowance, size: maxPrefixBytes - 4096}
	if err := q.hold(&packet.ClientBoundMapItemData{Pixels: with.Pixels}); !errors.Is(err, errBacklogFull) || q.limit != "decoded_storage" || q.extra != 0 || q.held != ordinaryAllowance {
		t.Fatalf("missing retained memory limit: %v, %s", err, q.limit)
	}
}

func TestAdmissionOrdinaryTotalLimit(t *testing.T) {
	var q pendingConn
	for i := range maxTotalPrefix {
		if err := q.hold(&packet.SetTime{Time: int32(i)}); err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
	}
	if err := q.hold(&packet.SetTime{}); !errors.Is(err, errBacklogFull) || q.limit != "total_packets" {
		t.Fatalf("ordinary packets bypassed the total limit: %v, %s", err, q.limit)
	}
	for i := range maxTotalPrefix {
		got, err := q.ReadPacket()
		if err != nil || got.(*packet.SetTime).Time != int32(i) {
			t.Fatalf("packet %d was dropped or reordered: %v", i, err)
		}
	}
}

func TestAdmissionExtendedLog(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&b, nil))
	q := pendingConn{held: ordinaryAllowance + 1000, moves: 1000}
	q.logExtendedAdmission(log)
	if b.Len() != 0 {
		t.Fatal("logged a join without ordinary overflow")
	}
	if err := q.hold(&packet.Text{TextType: packet.TextTypeRaw, Message: "private"}); err != nil {
		t.Fatal(err)
	}
	q.logExtendedAdmission(log)
	var fields map[string]any
	if err := json.Unmarshal(b.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "time")
	delete(fields, "level")
	if len(fields) != 5 || fields["msg"] != "managed extended prefix admitted" ||
		fields["held_packets"] != float64(q.held) || fields["held_moves"] != float64(q.moves) ||
		fields["held_extra_storage"] != float64(q.extra) || fields["attempted_body_bytes"] != float64(q.size) {
		t.Fatalf("unexpected extended admission log: %s", b.String())
	}
}
