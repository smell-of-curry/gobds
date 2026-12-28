package session

import (
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

func TestLevelSoundCountsAreBounded(t *testing.T) {
	var counts LevelSoundCounts
	for _, name := range knownSounds {
		if len(name) > 32 {
			t.Fatal("review classifier maximum length")
		}
		counts.Observe(&packet.LevelSoundEvent{SoundType: name})
	}
	for _, name := range []string{"", "other", "Step", "step.loop", "private-event", strings.Repeat("x", 65536)} {
		counts.Observe(&packet.LevelSoundEvent{SoundType: name})
	}
	got := counts.Delta()
	if len(got) != len(knownSounds)+1 || got["other"] != 6 {
		t.Fatal("unexpected counter vocabulary")
	}
	for _, name := range knownSounds {
		if got[name] != 1 {
			t.Fatal("missing or duplicate bucket")
		}
	}
	if len(counts.Delta()) != 0 {
		t.Fatal("counter did not rotate")
	}
	counts.buckets[0].Store(math.MaxUint64 - 1)
	counts.Observe(&packet.LevelSoundEvent{SoundType: knownSounds[0]})
	if counts.Delta()[knownSounds[0]] != math.MaxUint64 {
		t.Fatal("incorrect counter width")
	}
}
func TestSoundSnapshotConcurrent(t *testing.T) {
	var counts LevelSoundCounts
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				counts.Observe(&packet.LevelSoundEvent{SoundType: packet.SoundEventStep})
			}
		})
	}
	var total uint64
	for range 150 {
		total += counts.Delta()["step"]
	}
	wg.Wait()
	total += counts.Delta()["step"]
	if total != 8000 {
		t.Fatal("lost or double-counted event", total)
	}
}
