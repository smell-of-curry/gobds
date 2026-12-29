package claim

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smell-of-curry/gobds/gobds/service"
)

const singleRow = `[{"_key":"one","data":{"claimId":"one","playerXUID":"owner","location":{"dimension":"minecraft:overworld","pos1":{"x":0,"z":0},"pos2":{"x":1,"z":1}}}}]`

var tagA = `W/"claims-v1-` + strings.Repeat("a", 64) + `"`
var tagB = `W/"claims-v1-` + strings.Repeat("b", 64) + `"`

func scriptedFactory(t *testing.T, handler http.HandlerFunc) *Factory {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return NewFactory(service.Config{Enabled: true, URL: server.URL}, "qa", DefaultPollInterval, DefaultMaxSnapshotAge, slog.Default())
}

func TestOnlyAcceptedSnapshotSuppliesValidator(t *testing.T) {
	steps := []struct {
		want, reply, body string
		code              int
		fail              bool
	}{
		{"", tagA, "", 304, true},
		{"", tagA, singleRow, 200, false},
		{tagA, tagB, strings.Replace(singleRow, "owner", "", 1), 200, true},
		{tagA, tagB, singleRow + "[]", 200, true},
		{tagA, tagB, "null", 200, true},
		{tagA, tagB, singleRow[:len(singleRow)-1] + "," + singleRow[1:], 200, true},
		{tagA, tagB, "", 304, true},
		{tagA, "", "", 304, true},
		{tagA, tagA, "", 304, false},
		{tagA, "", singleRow, 200, false},
		{"", "", "", 304, true},
		{"", tagB, "[]", 200, false},
		{tagB, tagB, "", 304, false},
		{tagB, tagA, singleRow, 200, false},
	}
	var i int
	f := scriptedFactory(t, func(w http.ResponseWriter, r *http.Request) {
		if i >= len(steps) {
			t.Error("unexpected retry")
			w.WriteHeader(304)
			return
		}
		step := steps[i]
		i++
		if r.Header.Get("If-Modified-Since") != "" || r.Header.Get("If-None-Match") != step.want {
			t.Errorf("request %d conditional header mismatch", i)
		}
		w.Header().Set("Last-Modified", "Tue, 14 Jul 2026 12:00:00 GMT")
		if step.reply != "" {
			w.Header().Set("ETag", step.reply)
		}
		w.WriteHeader(step.code)
		_, _ = fmt.Fprint(w, step.body)
	})
	for index, step := range steps {
		before := f.snapshot.Load()
		err := f.Fetch()
		after := f.snapshot.Load()
		if (err != nil) != step.fail || step.fail != (before == after) {
			t.Fatalf("step %d: unexpected publication, error %v", index, err)
		}
		if step.fail {
			continue
		}
		if step.code == 304 && (before.GeneratedAt != after.GeneratedAt || before.Generation >= after.Generation ||
			after.FetchedAt.Before(before.FetchedAt) || (after.ClaimCount != 0 && &before.claims[0] != &after.claims[0])) {
			t.Fatal("304 must revalidate without rebuilding or mutating the index")
		}
		if after.etag != step.reply {
			t.Fatal("validator must match accepted data")
		}
	}
}

func TestUnusableSnapshotRequiresFullRefresh(t *testing.T) {
	f := scriptedFactory(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			t.Error("sent unusable validator")
		}
		w.Header().Set("ETag", tagA)
		w.WriteHeader(304)
	})
	for _, bad := range []*Snapshot{
		{etag: tagA, FetchedAt: time.Now(), PolicyVersion: 99, SchemaVersion: SchemaVersion},
		{etag: tagA, FetchedAt: time.Now().Add(-46 * time.Second), PolicyVersion: PolicyVersion, SchemaVersion: SchemaVersion},
	} {
		f.snapshot.Store(bad)
		if f.Fetch() == nil || f.snapshot.Load() != bad {
			t.Fatal("invalid revalidation")
		}
	}
}

func TestConcurrentReadsThroughRollover(t *testing.T) {
	var requests int
	f := scriptedFactory(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		tag, owner := tagA, "owner"
		if (requests/3)%2 == 1 {
			tag, owner = tagB, "other"
		}
		w.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(304)
			return
		}
		_, _ = fmt.Fprint(w, strings.Replace(singleRow, "owner", owner, 1))
	})
	f.generation.Store(^uint64(0) - 1)
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			for range 8 {
				if err := f.Fetch(); err != nil {
					t.Error(err)
					return
				}
				s, status := f.Snapshot(time.Now())
				if status != QueryReady || s.ClaimCount != 1 ||
					(s.etag == tagA) != (s.claims[0].OwnerXUID == "owner") {
					t.Error("partial snapshot")
				}
			}
		})
	}
	group.Wait()
}

func TestExpiringWhileInFlightCannotRenew(t *testing.T) {
	// Delay a matched response past a deliberately short test deadline.
	f := scriptedFactory(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != tagA {
			t.Error("expected published validator")
		}
		time.Sleep(110 * time.Millisecond)
		w.Header().Set("ETag", tagA)
		w.WriteHeader(http.StatusNotModified)
	})
	f.maxSnapshotAge = 100 * time.Millisecond
	before, err := BuildSnapshot(map[string]PlayerClaim{}, 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	before.etag = tagA
	f.snapshot.Store(before)
	if f.Fetch() == nil || f.snapshot.Load() != before {
		t.Fatal("late validator extended the freshness window")
	}
}
