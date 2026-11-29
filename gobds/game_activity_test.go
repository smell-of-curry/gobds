package gobds

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/smell-of-curry/gobds/gobds/session"
)

func TestGameActivityReportsWorldCoverageAndRetriesTerminalSnapshots(t *testing.T) {
	var mu sync.Mutex
	var received []activityBatch
	var reject bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("missing ingester authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var batch activityBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error("invalid session observations")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		received = append(received, batch)
		if reject {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &gameActivityConfig{
		endpoint: server.URL, token: "fixture-token", client: server.Client(), worlds: map[string]bool{"GOLD": true, "SILVER": true},
	}
	a := cfg.world("gold", log)
	start := time.Date(2026, 11, 28, 19, 30, 20, 0, time.UTC)
	if cfg.world("BETA", log) != nil || a.start("0", start) != "" || a.start("", start) != "" {
		t.Fatal("an excluded world or missing identity was accepted")
	}
	flush := func(at time.Time) error { return a.flush(t.Context(), at, true) }
	if err := flush(start); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(received) != 1 || !received[0].Heartbeat || received[0].Sessions == nil || len(received[0].Sessions) != 0 {
		t.Error("expected an empty world heartbeat")
	}
	mu.Unlock()

	id := a.start("12345", start.Add(time.Second))
	transfer := cfg.world("SILVER", log).start("12345", start.Add(70*time.Second))
	if transfer == "" || transfer == id {
		t.Fatal("a transferred player must have a separate world connection UUID")
	}
	if err := flush(start.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := flush(start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	a.end(id, start.Add(65*time.Second))
	a.end(id, start.Add(67*time.Second))

	mu.Lock()
	reject = true
	mu.Unlock()
	if err := flush(start.Add(70 * time.Second)); err == nil {
		t.Fatal("expected endpoint failure")
	}
	mu.Lock()
	reject = false
	mu.Unlock()
	if err := flush(start.Add(75 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := flush(start.Add(80 * time.Second)); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 6 {
		t.Fatalf("received %d requests, want six lifecycle and coverage requests", len(received))
	}
	join := received[1].Sessions[0]
	heartbeat := received[2].Sessions[0]
	if join.SessionID != id || join.World != "GOLD" || join.EndedAt != nil ||
		join.StartedAt != start.Add(time.Second).Format(activityTimestamp) || join.LastSeen != join.StartedAt ||
		heartbeat.LastSeen != start.Add(time.Minute).Format(activityTimestamp) || !received[3].Heartbeat {
		t.Error("join, connected snapshot, or ordered coverage marker was incorrect")
	}
	for _, batch := range received[4:] {
		ended := batch.Sessions[0]
		if ended.SessionID != id || ended.EndedAt == nil || *ended.EndedAt != start.Add(65*time.Second).Format(activityTimestamp) ||
			ended.LastSeen != *ended.EndedAt || batch.ObservedAt < ended.LastSeen {
			t.Error("terminal observation changed during retry")
		}
	}
}

func TestGameActivityBatchesBeforePublishingCoverage(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	var failed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch activityBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error("invalid session observations")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, len(batch.Sessions))
		if len(sizes) == 2 && !failed {
			failed = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if batch.Heartbeat != (len(batch.Sessions) == 0) {
			t.Error("coverage markers must be separate from session observations")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	cfg := gameActivityConfig{endpoint: server.URL, client: server.Client(), worlds: map[string]bool{"GOLD": true}}
	a := cfg.world("GOLD", slog.New(slog.NewTextHandler(io.Discard, nil)))
	start := time.Now()
	for i := 0; i <= activityMaxBatch; i++ {
		a.start("12345", start)
	}
	if err := a.flush(t.Context(), start, true); err == nil {
		t.Fatal("expected the second batch to fail")
	}
	if err := a.flush(t.Context(), start.Add(time.Second), true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []int{activityMaxBatch, 1, activityMaxBatch, 1, 0}
	if len(sizes) != len(want) {
		t.Fatalf("observed batch lengths %v, want %v", sizes, want)
	}
	for i := range want {
		if sizes[i] != want[i] {
			t.Fatalf("observed batch lengths %v, want %v", sizes, want)
		}
	}
}

func TestGameActivityTracksAnActualProxySession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	offline := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: log}
	backend, err := offline.Listen("raknet", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	backendSpawned := make(chan error, 1)
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			backendSpawned <- err
			return
		}
		backendSpawned <- conn.(*minecraft.Conn).StartGameContext(ctx, minecraft.GameData{})
	}()

	direct, err := offline.Listen("raknet", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	cfg := &gameActivityConfig{worlds: map[string]bool{"GOLD": true}}
	a := cfg.world("GOLD", log)
	dialUpstream := (UserConfig{}).dialerFunc(backend.Addr().String(), "raknet", log)
	srv := &Server{Name: "GOLD", Log: log, DialerFunc: func(id login.IdentityData, client login.ClientData, ctx context.Context) (session.Conn, error) {
		id.XUID = ""
		return dialUpstream(id, client, ctx)
	}}
	gb := &GoBDS{conf: &Config{Log: log, EncryptionKey: "fixture"}}
	var sessions sync.WaitGroup
	listenerDone := make(chan struct{})
	go func() {
		gb.serveListener(srv, activityFixtureListener{listener{direct}}, &sessions, ctx, a)
		close(listenerDone)
	}()

	dialer := minecraft.Dialer{
		ErrorLog: log, IdentityData: login.IdentityData{DisplayName: "Telemetry"},
	}
	client, err := dialer.DialContext(ctx, "raknet", direct.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.DoSpawnContext(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-backendSpawned:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("backend spawn did not complete")
	}

	var started activityBatch
	for len(started.Sessions) == 0 {
		started = a.sample(time.Now(), false)
		select {
		case <-ctx.Done():
			t.Fatal("proxy never recorded the spawned client")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if started.Sessions[0].XUID != "12345" || started.Sessions[0].EndedAt != nil {
		t.Error("proxy did not record the joined connection")
	}
	_ = client.Close()
	_ = direct.Close()
	<-listenerDone
	sessions.Wait()
	ended := a.sample(time.Now(), false)
	if len(ended.Sessions) != 1 || ended.Sessions[0].SessionID != started.Sessions[0].SessionID || ended.Sessions[0].EndedAt == nil {
		t.Fatal("proxy did not close the same connection record")
	}
}

// Supply an identity after the test's offline login. The production listener
// verifies Xbox authentication before delivering the same identity interface.
type activityFixtureListener struct{ listener }

func (l activityFixtureListener) Accept() (session.Conn, error) {
	conn, err := l.listener.Accept()
	if err != nil {
		return nil, err
	}
	return activityFixtureConn{conn.(*minecraft.Conn)}, nil
}

func (l activityFixtureListener) Disconnect(conn session.Conn, reason string) error {
	return l.listener.Disconnect(conn.(activityFixtureConn).Conn, reason)
}

type activityFixtureConn struct{ *minecraft.Conn }

func (c activityFixtureConn) IdentityData() login.IdentityData {
	id := c.Conn.IdentityData()
	id.XUID = "12345"
	return id
}
