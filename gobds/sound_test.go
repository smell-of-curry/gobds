package gobds

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/session"
)

func TestPendingSoundsAcrossReports(t *testing.T) {
	var metrics joinMetrics
	probe := &privateDialProtocol{Protocol: minecraft.DefaultProtocol, backendSounds: &metrics.backendSounds}
	probe.finish()
	var q pendingConn
	pk := &packet.LevelSoundEvent{SoundType: packet.SoundEventNote, EntityType: "private", ExtraData: 88, EntityUniqueID: 987654321}
	if e := q.hold(probe.ConvertToLatest(pk, nil)[0]); e != nil {
		t.Fatal(e)
	}
	first := metrics.snapshot("TEST", time.Now())
	if len(first.ClientSounds) != 0 || first.BackendSounds["note"] != 1 {
		t.Fatal("first window")
	}
	if got, e := q.ReadPacket(); e != nil || got != pk {
		t.Fatal("changed queued event")
	}
	if second := metrics.snapshot("TEST", time.Now()); len(second.BackendSounds) != 0 {
		t.Fatal("replayed twice")
	}
	// A failed queue records its subset, including the rejected attempt.
	blocked := &pendingConn{size: maxPrefixBytes}
	unknown := &packet.LevelSoundEvent{SoundType: "private-event", EntityType: "private", EntityUniqueID: 987654321}
	if e := blocked.hold(probe.ConvertToLatest(unknown, nil)[0]); !errors.Is(e, errBacklogFull) {
		t.Fatal("budget changed")
	}
	var out bytes.Buffer
	blocked.logBacklog(slog.New(slog.NewJSONHandler(&out, nil)))
	if !bytes.Contains(out.Bytes(), []byte(`"pending_level_sounds":{"other":1}`)) || bytes.Contains(out.Bytes(), []byte("private")) || bytes.Contains(out.Bytes(), []byte("987654321")) {
		t.Fatal("unexpected queue diagnostics")
	}
	if blocked.soundAttempts != 1 {
		t.Fatal("missing rejected attempt")
	}
	if third := metrics.snapshot("TEST", time.Now()); len(third.BackendSounds) != 1 || third.BackendSounds["other"] != 1 {
		t.Fatal("rejected event missing")
	}
}
func TestPendingSoundWindow(t *testing.T) {
	var m joinMetrics
	var q pendingConn
	if err := q.hold(&packet.LevelSoundEvent{SoundType: packet.SoundEventChestOpen}); err != nil {
		t.Fatal(err)
	}
	if err := q.hold(&packet.SetTime{}); err != nil {
		t.Fatal(err)
	}
	if m.snapshot("TEST", time.Now()).PendingSounds != nil {
		t.Fatal("unfinished admission")
	}
	m.recordPendingSounds(q.soundAttempts)
	m.recordPendingSounds(0)
	m.recordPendingSounds(2)
	report := m.snapshot("TEST", time.Now())
	if report.PendingSounds == nil || *report.PendingSounds != (pendingSoundWindow{Queues: 3, Attempts: 3, MaxPerQueue: 2}) {
		t.Fatal("pending sound accounting")
	}
	if m.snapshot("TEST", time.Now()).PendingSounds != nil {
		t.Fatal("counts carried into next window")
	}
}

func TestSoundReportEnvelope(t *testing.T) {
	var m joinMetrics
	for i := range m.windows {
		for j := range m.windows[i].outcomes {
			m.windows[i].outcomes[j] = math.MaxUint64
		}
		for j := range m.windows[i].latencies {
			for k := range m.windows[i].latencies[j] {
				m.windows[i].latencies[j][k] = math.MaxUint64
			}
		}
	}
	m.clientSounds.Observe(&packet.LevelSoundEvent{SoundType: "unmapped-private"})
	m.backendSounds.Observe(&packet.LevelSoundEvent{SoundType: packet.SoundEventStep})
	r := m.snapshot("TEST", time.Now())
	if r.ClientSounds["other"] != 1 || r.BackendSounds["step"] != 1 || len(r.BackendSounds) != 1 || len(r.ClientSounds) != 1 {
		t.Fatal("mixed directions")
	}
	// Larger than the fixed vocabulary and the largest allowed labels.
	r.PendingSounds = &pendingSoundWindow{Queues: math.MaxUint64, Attempts: math.MaxUint64, MaxPerQueue: math.MaxUint64}
	for i := range session.LevelSoundClassCount {
		label := string(rune('A'+i)) + "01234567890123456789012345678901"
		r.ClientSounds[label] = math.MaxUint64
		r.BackendSounds[label] = math.MaxUint64
	}
	raw, e := json.Marshal(r)
	if e != nil || len(raw) > 16384 || bytes.Contains(raw, []byte("unmapped-private")) {
		t.Fatal("report is not safe for the manager parser")
	}
	t.Logf("worst-case report bytes=%d", len(raw))
}
