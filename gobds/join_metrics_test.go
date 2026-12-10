package gobds

import (
	"testing"
	"time"
)

func TestJoinMetricsCarriesPendingConnectionsAcrossIntervals(t *testing.T) {
	start := time.Unix(1000, 0)
	metrics := joinMetrics{startedAt: start}
	metrics.packNegotiationStarted(joinNetherNet)
	metrics.accepted(joinNetherNet)

	first := metrics.snapshot("GOLD", start.Add(time.Minute))
	nether := first.Transports["nethernet"]
	if first.Server != "GOLD" || first.PeriodMS != 60000 ||
		nether.PackNegotiationsStarted != 1 || nether.Accepted != 1 || nether.InFlight != 1 || len(nether.Outcomes) != 0 {
		t.Fatalf("wrong first report: %+v", first)
	}

	var timings joinTimings
	timings[joinAdmission] = joinTiming{duration: 10 * time.Millisecond, observed: true}
	timings[joinBackendDial] = joinTiming{duration: time.Minute + 1, observed: true}
	metrics.finished(joinNetherNet, joinClientSpawnFailed, &timings)
	metrics.accepted(joinRakNet)
	metrics.finished(joinRakNet, joinDuplicateXUID, nil)

	second := metrics.snapshot("GOLD", start.Add(2*time.Minute))
	nether = second.Transports["nethernet"]
	raknet := second.Transports["raknet"]
	if nether.Accepted != 0 || nether.InFlight != 0 || nether.Outcomes["client_spawn_failed"] != 1 ||
		raknet.Accepted != 1 || raknet.InFlight != 0 || raknet.Outcomes["duplicate_xuid"] != 1 {
		t.Fatalf("wrong second report: %+v", second)
	}
	if nether.LatencyMS["admission"][0] != 1 ||
		nether.LatencyMS["backend_dial"][len(second.BucketUpperBoundsMS)] != 1 {
		t.Fatalf("wrong boundary buckets: %+v", nether.LatencyMS)
	}
	if _, ok := nether.LatencyMS["client_spawn"]; ok {
		t.Fatal("a failed phase should not produce a completion latency")
	}

	third := metrics.snapshot("GOLD", start.Add(3*time.Minute))
	nether = third.Transports["nethernet"]
	if nether.Accepted != 0 || nether.InFlight != 0 || len(nether.Outcomes) != 0 || len(nether.LatencyMS) != 0 {
		t.Fatalf("previous interval leaked into the next report: %+v", third)
	}
}
