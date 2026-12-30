package gobds

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/smell-of-curry/gobds/gobds/session"
)

const joinMetricsPeriod = time.Minute

type joinTransport uint8

const (
	joinRakNet joinTransport = iota
	joinNetherNet
	joinUnknownTransport
	joinTransportCount
)

var joinTransportNames = [joinTransportCount]string{rakNetTransportName, netherNetTransportName, "unknown"}

func transportForListener(l Listener) joinTransport {
	switch l.(type) {
	case listener:
		return joinRakNet
	case netherNetListener:
		return joinNetherNet
	default:
		return joinUnknownTransport
	}
}

type joinOutcome uint8

const (
	joinSucceeded joinOutcome = iota
	joinDuplicateXUID
	joinVPNRejected
	joinHubAuthDenied
	joinHubAuthFailed
	joinWhitelistRejected
	joinCapacityRejected
	joinBackendDialFailed
	joinBackendDialTimeout
	joinClientSpawnFailed
	joinBackendSpawnFailed
	joinBothSpawnsFailed
	joinManagedIdentityFailed
	joinManagedReadyFailed
	joinManagedAdmissionFailed
	joinManagedClientClosed
	joinManagedTimeout
	joinManagedBacklogFull
	joinOutcomeCount
)

var joinOutcomeNames = [joinOutcomeCount]string{
	"joined", "duplicate_xuid", "vpn_rejected", "hub_auth_denied", "hub_auth_failed",
	"whitelist_rejected", "capacity_rejected", "backend_dial_failed", "backend_dial_timeout",
	"client_spawn_failed", "backend_spawn_failed", "both_spawns_failed",
	"managed_identity_failed", "managed_ready_failed", "managed_admission_failed",
	"managed_client_closed", "managed_timeout", "managed_backlog_full",
}

// hubTicketResult counts what the Hub check before the packs changed. Refusals
// here never reach accepted or outcomes. hub_auth_denied stays the count of
// refusals after the packs.
type hubTicketResult uint8

const (
	hubTicketRefusedMissing hubTicketResult = iota
	hubTicketRefusedExpired
	hubTicketUndecided
	hubTicketExpiredDuringPacks
	hubTicketResultCount
)

var hubTicketResultNames = [hubTicketResultCount]string{
	"refused_before_packs_missing", "refused_before_packs_expired",
	"undecided_before_packs", "expired_during_packs",
}

type joinPhase uint8

const (
	joinAdmission joinPhase = iota
	joinBackendDial
	joinClientSpawn
	joinBackendSpawn
	joinAcceptedToReady
	joinPhaseCount
)

var joinPhaseNames = [joinPhaseCount]string{
	"admission", "backend_dial", "client_spawn", "backend_spawn", "accepted_to_ready",
}

// The last bucket records durations above the largest finite boundary.
var joinBucketUpperBoundsMS = [...]int64{10, 25, 50, 100, 250, 500, 1000, 2000, 5000, 10000, 30000, 60000}

type joinHistogram [len(joinBucketUpperBoundsMS) + 1]uint64

func (h *joinHistogram) record(duration time.Duration) {
	for i, bound := range joinBucketUpperBoundsMS {
		if duration <= time.Duration(bound)*time.Millisecond {
			h[i]++
			return
		}
	}
	h[len(joinBucketUpperBoundsMS)]++
}

type joinTiming struct {
	duration time.Duration
	observed bool
}

type joinTimings [joinPhaseCount]joinTiming

func (t *joinTimings) observe(phase joinPhase, since time.Time) {
	t[phase] = joinTiming{duration: time.Since(since), observed: true}
}

type joinWindowCounters struct {
	packNegotiationsStarted uint64
	accepted                uint64
	sessionsEnded           uint64
	outcomes                [joinOutcomeCount]uint64
	hubTickets              [hubTicketResultCount]uint64
	latencies               [joinPhaseCount]joinHistogram
}

// joinMetrics is per world. It holds fixed counters, never user identities,
// addresses, packet payloads, or per-session history.
type joinMetrics struct {
	clientSounds  session.LevelSoundCounts
	backendSounds session.LevelSoundCounts
	pendingSounds pendingSoundWindow
	mu            sync.Mutex
	startedAt     time.Time
	inFlight      [joinTransportCount]uint64
	windows       [joinTransportCount]joinWindowCounters
}

// Record a managed queue once when admission ends, including failed joins
// and the rejected attempt. This is a subset of backend decodes, possibly
// spanning several decode windows. Never add these counts to backend totals.
type pendingSoundWindow struct {
	Queues      uint64 `json:"queues"`
	Attempts    uint64 `json:"attempts"`
	MaxPerQueue uint64 `json:"max_per_queue"`
}

func (m *joinMetrics) recordPendingSounds(n uint64) {
	m.mu.Lock()
	m.pendingSounds.Queues++
	m.pendingSounds.Attempts += n
	m.pendingSounds.MaxPerQueue = max(m.pendingSounds.MaxPerQueue, n)
	m.mu.Unlock()
}

func (m *joinMetrics) packNegotiationStarted(transport joinTransport) {
	m.mu.Lock()
	m.windows[transport].packNegotiationsStarted++
	m.mu.Unlock()
}

func (m *joinMetrics) hubTicket(transport joinTransport, result hubTicketResult) {
	m.mu.Lock()
	m.windows[transport].hubTickets[result]++
	m.mu.Unlock()
}

func (m *joinMetrics) accepted(transport joinTransport) {
	m.mu.Lock()
	m.windows[transport].accepted++
	m.inFlight[transport]++
	m.mu.Unlock()
}

func (m *joinMetrics) finished(transport joinTransport, outcome joinOutcome, timings *joinTimings) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.inFlight[transport]--
	window := &m.windows[transport]
	window.outcomes[outcome]++
	if timings == nil {
		return
	}
	for phase, timing := range timings {
		if timing.observed {
			window.latencies[phase].record(timing.duration)
		}
	}
}

func (m *joinMetrics) sessionEnded(transport joinTransport) {
	m.mu.Lock()
	m.windows[transport].sessionsEnded++
	m.mu.Unlock()
}

type joinTransportReport struct {
	PackNegotiationsStarted uint64                   `json:"pack_negotiations_started"`
	Accepted                uint64                   `json:"accepted"`
	InFlight                uint64                   `json:"in_flight"`
	SessionsEnded           uint64                   `json:"sessions_ended"`
	Outcomes                map[string]uint64        `json:"outcomes"`
	HubTickets              map[string]uint64        `json:"hub_tickets,omitempty"`
	LatencyMS               map[string]joinHistogram `json:"latency_ms"`
}

type joinMetricsReport struct {
	PendingSounds       *pendingSoundWindow            `json:"pending_level_sound_summary,omitempty"`
	ClientSounds        map[string]uint64              `json:"level_sound_client_reads,omitempty"`
	BackendSounds       map[string]uint64              `json:"level_sound_backend_decodes,omitempty"`
	Type                string                         `json:"type"`
	SchemaVersion       int                            `json:"schema_version"`
	Server              string                         `json:"server"`
	StartedAt           time.Time                      `json:"started_at"`
	EndedAt             time.Time                      `json:"ended_at"`
	PeriodMS            int64                          `json:"period_ms"`
	BucketUpperBoundsMS []int64                        `json:"bucket_upper_bounds_ms"`
	Transports          map[string]joinTransportReport `json:"transports"`
}

// snapshot rotates bucket counters atomically. In-flight joins carry into the
// next interval because attempts and outcomes can land in different windows.
func (m *joinMetrics) snapshot(world string, now time.Time) joinMetricsReport {
	m.mu.Lock()
	start := m.startedAt
	pending := m.pendingSounds
	m.pendingSounds = pendingSoundWindow{}
	windows, inFlight := m.windows, m.inFlight
	m.startedAt = now
	m.windows = [joinTransportCount]joinWindowCounters{}
	m.mu.Unlock()

	report := joinMetricsReport{
		ClientSounds: m.clientSounds.Delta(), BackendSounds: m.backendSounds.Delta(),
		Type: "join_metrics", SchemaVersion: 1, Server: world,
		StartedAt: start.UTC(), EndedAt: now.UTC(), PeriodMS: now.Sub(start).Milliseconds(),
		BucketUpperBoundsMS: joinBucketUpperBoundsMS[:],
		Transports:          make(map[string]joinTransportReport, joinTransportCount),
	}
	if pending.Queues > 0 {
		report.PendingSounds = &pending
	}
	for i := range windows {
		window := &windows[i]
		transport := joinTransportReport{
			PackNegotiationsStarted: window.packNegotiationsStarted,
			Accepted:                window.accepted,
			InFlight:                inFlight[i],
			SessionsEnded:           window.sessionsEnded,
			Outcomes:                make(map[string]uint64),
			HubTickets:              make(map[string]uint64),
			LatencyMS:               make(map[string]joinHistogram),
		}
		for outcome, count := range window.outcomes {
			if count != 0 {
				transport.Outcomes[joinOutcomeNames[outcome]] = count
			}
		}
		for result, count := range window.hubTickets {
			if count != 0 {
				transport.HubTickets[hubTicketResultNames[result]] = count
			}
		}
		for phase, histogram := range window.latencies {
			if histogram != (joinHistogram{}) {
				transport.LatencyMS[joinPhaseNames[phase]] = histogram
			}
		}
		report.Transports[joinTransportNames[i]] = transport
	}
	return report
}

func (m *joinMetrics) writeDelta(out io.Writer, world string) {
	_ = json.NewEncoder(out).Encode(m.snapshot(world, time.Now()))
}

func (m *joinMetrics) run(ctx context.Context, out io.Writer, world string) {
	ticker := time.NewTicker(joinMetricsPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.writeDelta(out, world)
		}
	}
}
