package gobds

import (
	"bytes"
	"errors"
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

func TestAdmissionOrdinaryCapAndAggregateDiagnostics(t *testing.T) {
	q := &pendingConn{}
	msg := &packet.Text{TextType: packet.TextTypeRaw, Message: "unlogged-payload"}
	for range maxOrdinaryPrefix {
		if err := q.hold(msg); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.hold(&packet.MoveActorAbsolute{}); err != nil {
		t.Fatal(err)
	}
	if err := q.hold(msg); !errors.Is(err, errBacklogFull) || q.limit != "ordinary_packets" || q.held != maxOrdinaryPrefix+1 {
		t.Fatalf("missing ordinary cap: %v", err)
	}
	var b bytes.Buffer
	q.logBacklog(slog.New(slog.NewJSONHandler(&b, nil)))
	if strings.Contains(b.String(), msg.Message) || !strings.Contains(b.String(), `"limit":"ordinary_packets"`) || !strings.Contains(b.String(), `"top_count":32769`) {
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
