package claim

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/smell-of-curry/gobds/gobds/service"
)

func TestFactoryFreshnessFailsOpenAfterMaximumAge(t *testing.T) {
	factory := NewFactory(service.Config{}, "test", time.Second, 3*time.Second, slog.Default())
	now := time.Unix(100, 0)
	snapshot, err := BuildSnapshot(map[string]PlayerClaim{
		"one": testSnapshotClaim("one", 0, 15),
	}, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	factory.snapshot.Store(snapshot)

	if _, status := factory.Snapshot(now.Add(3 * time.Second)); status != QueryReady {
		t.Fatalf("snapshot at max age should remain ready, got %v", status)
	}
	if _, status := factory.Snapshot(now.Add(3*time.Second + time.Nanosecond)); status != QueryStale {
		t.Fatalf("old snapshot should fail open as stale, got %v", status)
	}
	factory.failureStatus.Store(uint32(QueryRefreshFailed))
	if _, status := factory.Snapshot(now.Add(4 * time.Second)); status != QueryRefreshFailed {
		t.Fatalf("failed refresh beyond max age should be explicit, got %v", status)
	}
}

func TestFactoryKeepsPreviousSnapshotWhenReplacementInvalid(t *testing.T) {
	valid := true
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if valid {
			_, _ = writer.Write([]byte(`[{"_key":"one","data":{"claimId":"one","playerXUID":"owner","location":{"dimension":"minecraft:overworld","pos1":{"x":0,"z":0},"pos2":{"x":1,"z":1}}}}]`))
			return
		}
		_, _ = writer.Write([]byte(`[{"_key":"bad","data":{"claimId":"bad","playerXUID":"owner","location":{"dimension":"invalid","pos1":{"x":0,"z":0},"pos2":{"x":1,"z":1}}}}]`))
	}))
	defer server.Close()

	factory := NewFactory(
		service.Config{Enabled: true, URL: server.URL},
		"test",
		time.Second,
		time.Minute,
		slog.Default(),
	)
	if err := factory.Fetch(); err != nil {
		t.Fatal(err)
	}
	previous, status := factory.Snapshot(time.Now())
	if status != QueryReady {
		t.Fatalf("initial status = %v", status)
	}
	valid = false
	if err := factory.Fetch(); err == nil {
		t.Fatal("invalid replacement must fail")
	}
	current, status := factory.Snapshot(time.Now())
	if status != QueryReady || current != previous {
		t.Fatal("fresh previous snapshot must survive invalid replacement without partial swap")
	}
}

func TestFactoryMissingAndUnsupportedSnapshotsFailOpen(t *testing.T) {
	factory := NewFactory(service.Config{}, "test", time.Second, 3*time.Second, slog.Default())
	if _, status := factory.Snapshot(time.Now()); status != QueryMissing {
		t.Fatalf("missing snapshot status = %v", status)
	}
	factory.snapshot.Store(&Snapshot{PolicyVersion: PolicyVersion + 1, FetchedAt: time.Now()})
	if _, status := factory.Snapshot(time.Now()); status != QueryUnsupported {
		t.Fatalf("unsupported snapshot status = %v", status)
	}
}

func TestOutageDoesNotMoveDeadlineAndRecoveryRequiresFullData(t *testing.T) {
	var attempts int
	f := scriptedFactory(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		switch attempts {
		case 1:
			w.Header().Set("ETag", tagA)
			_, _ = w.Write([]byte(singleRow))
		case 2, 3, 4, 5:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			if r.Header.Get("If-None-Match") != "" {
				t.Error("expired snapshot revalidated instead of reloaded")
			}
			w.Header().Set("ETag", tagB)
			_, _ = w.Write([]byte("[]"))
		}
	})
	if err := f.Fetch(); err != nil {
		t.Fatal(err)
	}
	accepted := f.snapshot.Load()
	if err := f.Fetch(); err == nil || accepted != f.snapshot.Load() {
		t.Fatal("failed polls must retain the same deadline")
	}
	end := accepted.FetchedAt.Add(DefaultMaxSnapshotAge)
	for at, want := range map[time.Time]QueryStatus{
		end.Add(-1): QueryReady, end: QueryReady, end.Add(1): QueryRefreshFailed,
	} {
		if got, status := f.Snapshot(at); got != accepted || status != want {
			t.Fatalf("status = %v, want %v", status, want)
		}
	}
	expired := *accepted
	expired.FetchedAt = time.Now().Add(-DefaultMaxSnapshotAge - time.Second)
	f.snapshot.Store(&expired)
	if err := f.Fetch(); err != nil {
		t.Fatal(err)
	}
	if got, status := f.Snapshot(time.Now()); status != QueryReady || got.ClaimCount != 0 || got.etag != tagB {
		t.Fatal("recovery did not replace the expired version")
	}
}
