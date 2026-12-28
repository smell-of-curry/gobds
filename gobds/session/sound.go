package session

import (
	"sync/atomic"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Keep the vocabulary finite. SoundType is a string supplied by a peer, so it
// must never become an output key, even when a new protocol adds sound types.
var knownSounds = [...]string{
	packet.SoundEventStep, packet.SoundEventStepBaby, packet.SoundEventHeavyStep,
	packet.SoundEventStepSand, packet.SoundEventStepLava, packet.SoundEventGallop,
	packet.SoundEventJump, packet.SoundEventLand, packet.SoundEventFlap, packet.SoundEventSwim,
	packet.SoundEventAmbient, packet.SoundEventHurt, packet.SoundEventDeath, packet.SoundEventHit,
	packet.SoundEventNote, packet.SoundEventPistonIn, packet.SoundEventPistonOut,
	packet.SoundEventPowerOn, packet.SoundEventPowerOff, packet.SoundEventBlockClick,
	packet.SoundEventBreak, packet.SoundEventBreakBlock, packet.SoundEventPlace,
	packet.SoundEventItemUseOn, packet.SoundEventExplode,
	packet.SoundEventRecordPlaying, packet.SoundEventRecordNull,
	packet.SoundEventFly, packet.SoundEventFall, packet.SoundEventFallBig,
	packet.SoundEventFallSmall, packet.SoundEventTakeoff, packet.SoundEventSpawn,
	packet.SoundEventAmbientBaby, packet.SoundEventAmbientInWater, packet.SoundEventAmbientCave,
	packet.SoundEventBreathe, packet.SoundEventWater, packet.SoundEventLava,
	packet.SoundEventLavaPop, packet.SoundEventSplash, packet.SoundEventBubbleColumnUpwards,
	packet.SoundEventBubbleColumnDownwards, packet.SoundEventBubblePop, packet.SoundEventBeaconAmbient,
	packet.SoundEventConduitAmbient, packet.SoundEventPop, packet.SoundEventPickup,
	packet.SoundEventEat, packet.SoundEventDrink, packet.SoundEventBurp,
	packet.SoundEventChestOpen, packet.SoundEventChestClosed, packet.SoundEventDoorOpen,
	packet.SoundEventDoorClose, packet.SoundEventPressurePlateClickOn, packet.SoundEventPressurePlateClickOff,
	packet.SoundEventSculkSensorPowerOn, packet.SoundEventSculkSensorPowerOff, packet.SoundEventTeleport,
	packet.SoundEventPortal, packet.SoundEventThrow, packet.SoundEventShoot,
	packet.SoundEventAttack, packet.SoundEventAttackNoDamage, packet.SoundEventAttackStrong,
	packet.SoundEventBow, packet.SoundEventBowHit, packet.SoundEventThunder,
	packet.SoundEventFire, packet.SoundEventUndefined,
}

const otherSound = len(knownSounds)

// LevelSoundClassCount includes the fallback bucket for report size checks.
const LevelSoundClassCount = otherSound + 1

var soundIndex = func() map[string]int {
	m := make(map[string]int, len(knownSounds))
	for i, name := range knownSounds {
		m[name] = i
	}
	return m
}()

// LevelSoundCounts tracks anonymous LevelSoundEvent classes at a single read
// boundary. No string or packet supplied by the peer is retained.
type LevelSoundCounts struct {
	buckets [LevelSoundClassCount]atomic.Uint64
}

// Observe counts an event without changing it. Long or unrecognized names
// take a single fixed bucket.
func (m *LevelSoundCounts) Observe(ev *packet.LevelSoundEvent) {
	if m == nil {
		return
	}
	index := otherSound
	if len(ev.SoundType) <= 32 {
		if known, ok := soundIndex[ev.SoundType]; ok {
			index = known
		}
	}
	m.buckets[index].Add(1)
}

// Delta rotates the buckets individually. A boundary event appears in one
// adjacent report even if a read overlaps a snapshot.
func (m *LevelSoundCounts) Delta() map[string]uint64 {
	if m == nil {
		return nil
	}
	var values map[string]uint64
	for i := range m.buckets {
		n := m.buckets[i].Swap(0)
		if n == 0 {
			continue
		}
		label := "other"
		if i != otherSound {
			label = knownSounds[i]
		}
		if values == nil {
			values = make(map[string]uint64)
		}
		values[label] = n
	}
	return values
}
