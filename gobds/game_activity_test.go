package gobds

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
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
		clientDimensions: true,
		countryLookup:    func(netip.Addr) string { return "US" },
	}
	a := cfg.world("gold", log)
	start := time.Date(2026, 11, 28, 19, 30, 20, 0, time.UTC)
	if cfg.world("BETA", log) != nil || a.start("0", login.ClientData{}, nil, start) != "" || a.start("", login.ClientData{}, nil, start) != "" || a.start("012345", login.ClientData{}, nil, start) != "" {
		t.Fatal("an excluded world or invalid identity was accepted")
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

	client := login.ClientData{LanguageCode: "EN_us", DeviceOS: protocol.DeviceAndroid, GameVersion: "1.26.50", MemoryTier: 3}
	id := a.start("12345", client, &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 19132}, start.Add(time.Second))
	transfer := cfg.world("SILVER", log).start("12345", client, nil, start.Add(70*time.Second))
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
	for _, sample := range []gameSession{join, heartbeat, received[4].Sessions[0], received[5].Sessions[0]} {
		if sample.Language != "en-US" || sample.DeviceOS != protocol.DeviceAndroid || sample.ClientVersion != "1.26.50" || sample.MemoryTier != 3 || sample.Country != "US" {
			t.Errorf("client dimensions changed across snapshots: language=%q device=%v version=%q memoryTier=%d country=%q",
				sample.Language, sample.DeviceOS, sample.ClientVersion, sample.MemoryTier, sample.Country)
		}
	}
	for _, batch := range received[4:] {
		ended := batch.Sessions[0]
		if ended.SessionID != id || ended.EndedAt == nil || *ended.EndedAt != start.Add(65*time.Second).Format(activityTimestamp) ||
			ended.LastSeen != *ended.EndedAt || batch.ObservedAt < ended.LastSeen {
			t.Error("terminal observation changed during retry")
		}
	}
}

func TestGameActivityOmitsDisabledAndUnsupportedClientDimensions(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := time.Now()
	tests := []struct {
		name    string
		enabled bool
		client  login.ClientData
	}{
		{"disabled", false, login.ClientData{LanguageCode: "en_US", DeviceOS: protocol.DeviceAndroid, GameVersion: "1.26.50", MemoryTier: 3}},
		{"unsupported", true, login.ClientData{LanguageCode: "private free text", DeviceOS: protocol.DeviceLinux + 1, GameVersion: "1.26.50 custom", MemoryTier: 5}},
		{"negative memory tier", true, login.ClientData{MemoryTier: -1}},
		{"ambiguous zero memory tier", true, login.ClientData{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &gameActivityConfig{worlds: map[string]bool{"GOLD": true}, clientDimensions: test.enabled}
			a := cfg.world("GOLD", log)
			a.start("12345", test.client, nil, now)
			sample := a.sample(now, false).Sessions[0]
			encoded, err := json.Marshal(sample)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"language", "deviceOS", "clientVersion", "memoryTier", "country"} {
				if _, present := fields[field]; present {
					t.Errorf("unexpected client dimension %q", field)
				}
			}
		})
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
		a.start("12345", login.ClientData{}, nil, start)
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
	for _, transport := range []string{"raknet", "nethernet"} {
		t.Run(transport, func(t *testing.T) { testGameActivityProxySession(t, transport, "") })
	}
}

func testGameActivityProxySession(t *testing.T, transport, mode string) {
	t.Helper()
	budget := 12 * time.Second
	if mode == "slow-mobile" {
		budget = 35 * time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	offline := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: log}
	backend, err := offline.Listen("raknet", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	voxelShapes := protocol.VoxelShapes{
		Shapes: []protocol.VoxelShape{{
			Cells:        protocol.VoxelCells{XSize: 1, YSize: 1, ZSize: 1, Storage: []uint8{1}},
			XCoordinates: []float32{0, 1},
			YCoordinates: []float32{0, 1},
			ZCoordinates: []float32{0, 1},
		}},
		NameMap:          []protocol.VoxelShapeNameEntry{{Name: "test:unit_cube", ID: 0}},
		CustomShapeCount: 1,
	}
	cfg := &gameActivityConfig{worlds: map[string]bool{"GOLD": true}, clientDimensions: true}
	a := cfg.world("GOLD", log)
	managed := newManagedFixture(t, mode)
	backendSpawned := make(chan error, 1)
	heard := make(chan bool, 1)
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			backendSpawned <- err
			return
		}
		b := conn.(*minecraft.Conn)
		err = b.StartGameContext(ctx, minecraft.GameData{VoxelShapes: voxelShapes, EntityUniqueID: -123})
		if err == nil && managed != nil {
			err = managed.script(ctx, b, a)
		}
		backendSpawned <- err
		if err == nil && mode == "managed" {
			for {
				pk, e := b.ReadPacket()
				if e != nil {
					heard <- false
					return
				}
				if sound, ok := pk.(*packet.LevelSoundEvent); ok {
					heard <- sound.SoundType == packet.SoundEventNote && sound.ExtraData == 789
					return
				}
			}
		}
	}()

	userCfg := UserConfig{}
	dialUpstream := userCfg.dialerFunc(backend.Addr().String(), "raknet", log)
	srv := &Server{Name: "GOLD", Log: log, LocalAddress: "127.0.0.1:0", DialerFunc: func(id login.IdentityData, client login.ClientData, ctx context.Context) (session.Conn, error) {
		id.XUID = ""
		upstream, err := dialUpstream(id, client, ctx)
		if err == nil && mode == "slow-mobile" {
			return &recordedIngress{Conn: upstream, events: managed.events}, nil
		}
		return upstream, err
	}}
	srv.joins.startedAt = time.Now()
	joinTransport := joinRakNet
	if transport == "nethernet" {
		joinTransport = joinNetherNet
	}
	offline.FetchResourcePacks = userCfg.listenConfig(srv, nil, joinTransport).FetchResourcePacks
	dialer := minecraft.Dialer{
		ErrorLog: log, IdentityData: login.IdentityData{DisplayName: "Telemetry"},
		ClientData: login.ClientData{LanguageCode: "es_MX",
			MemoryTier: 4, DeviceOS: protocol.DeviceAndroid},
	}
	replayed := make(chan string, 1)
	observeReplay := mode == "slow-mobile" || mode == "managed"
	if managed != nil {
		srv.IdentityPublisher = managed.publisher
		dialer.PacketFunc = managed.pauseClient(ctx)
		if observeReplay {
			// Wait for both markers at the client transport before reading.
			// A concurrent ReadPacket can otherwise race the dialer's transfer
			// of a previous packet from its single slot to its deferred list.
			var markers []string
			inner := dialer.PacketFunc
			dialer.PacketFunc = func(h packet.Header, p []byte, src, dst net.Addr) {
				inner(h, p, src, dst)
				switch h.PacketID {
				case packet.IDText:
					var text packet.Text
					text.Marshal(protocol.NewReader(bytes.NewBuffer(p), 0, false))
					markers = append(markers, text.Message)
				case packet.IDSetTime:
					var tail packet.SetTime
					tail.Marshal(protocol.NewReader(bytes.NewBuffer(p), 0, false))
					if tail.Time == replayTailTime {
						select {
						case replayed <- strings.Join(markers, ","):
						default:
						}
					}
				}
			}
		}
	}
	var direct Listener
	var dialClient func() (*minecraft.Conn, error)
	if transport == "nethernet" {
		l, err := userCfg.netherNetListener(srv, offline, NetherNetConfig{PublicIP: "127.0.0.1"}, netherNetListenOpts{
			udpIP: net.ParseIP("127.0.0.1"), allowAnonymous: true, keyPath: t.TempDir() + "/fixture.pem",
		})
		if err != nil {
			t.Fatal(err)
		}
		direct = l
		address := "http://" + l.(netherNetListener).endpoint.tcp.Addr().String()
		dialClient = func() (*minecraft.Conn, error) {
			return dialer.DialContextNetwork(ctx, minecraft.NetherNet{
				Signaling: endpoint.NewClient(), Dialer: nethernet.Dialer{
					API: loopbackNetherNetAPI(t), DisableTrickleICE: true, Log: log,
				}, Log: log,
			}, address)
		}
	} else {
		l, err := offline.Listen("raknet", srv.LocalAddress)
		if err != nil {
			t.Fatal(err)
		}
		direct = listener{l}
		dialClient = func() (*minecraft.Conn, error) { return dialer.DialContext(ctx, "raknet", l.Addr().String()) }
	}
	defer direct.Close()
	gb := &GoBDS{conf: &Config{Log: log}}
	var sessions sync.WaitGroup
	listenerDone := make(chan struct{})
	go func() {
		gb.serveListener(srv, activityFixtureListener{direct}, &sessions, ctx, a, transportForListener(direct))
		close(listenerDone)
	}()

	client, err := dialClient()
	if mode == "aborted" || mode == "denied" {
		if err == nil {
			defer client.Close()
			err = client.DoSpawnContext(ctx)
			_ = client.SetReadDeadline(time.Now().Add(4 * time.Second))
			for err == nil {
				_, err = client.ReadPacket()
			}
		}
		if mode == "denied" && !strings.Contains(err.Error(), "Admission denied") {
			t.Fatalf("lost backend kick: %v", err)
		}
		select {
		case e := <-backendSpawned:
			if e != nil {
				t.Fatal(e)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		_ = direct.Close()
		<-listenerDone
		sessions.Wait()
		metrics := srv.joins.snapshot(srv.Name, time.Now()).Transports[transport]
		if metrics.Outcomes["joined"] != 0 || metrics.InFlight != 0 || len(a.sample(time.Now(), false).Sessions) != 0 {
			t.Fatal("failed admission counted as joined")
		}
		want := map[string]string{"aborted": "managed_identity_failed", "denied": "managed_admission_failed"}[mode]
		if metrics.Outcomes[want] != 1 {
			t.Fatalf("outcomes %v, want %s", metrics.Outcomes, want)
		}
		return
	}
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

	if got := client.GameData().VoxelShapes; !reflect.DeepEqual(got, voxelShapes) {
		t.Fatalf("client received voxel registry %+v, want %+v", got, voxelShapes)
	}

	if observeReplay {
		select {
		case got := <-replayed:
			if got != "first,second" {
				t.Fatalf("text order at the client transport: %q", got)
			}
		case <-ctx.Done():
			t.Fatal("missing tail of delayed admission")
		}
	}
	if managed != nil {
		readTimeout := 3 * time.Second
		if mode == "slow-mobile" {
			readTimeout = budget
		}
		_ = client.SetReadDeadline(time.Now().Add(readTimeout))
		count := 0
		var sounds []packet.LevelSoundEvent
		seen := make([]bool, pendingMoves+1)
		for _, want := range []string{"first", "second"} {
			for {
				pk, e := client.ReadPacket()
				if e != nil {
					t.Fatal(e)
				}
				if _, ok := pk.(*packet.ScriptMessage); ok {
					t.Fatal("identity signal escaped to client")
				}
				switch event := pk.(type) {
				case *packet.LevelSoundEvent:
					sounds = append(sounds, *event)
				case *packet.MoveActorAbsolute, *packet.ClientBoundMapItemData, *packet.SetActorMotion:
					if mode != "slow-mobile" {
						continue
					}
					count++
					select {
					case original := <-managed.events:
						if want != "second" || !reflect.DeepEqual(pk, original) {
							t.Fatalf("event %d: received %v, ingress %v", count, pk, original)
						}
					case <-ctx.Done():
						t.Fatal("client received a packet absent from proxy input")
					}
					if move, ok := event.(*packet.MoveActorAbsolute); ok {
						id := move.EntityRuntimeID
						if id == 0 || id > pendingMoves || seen[id] {
							t.Fatalf("unexpected move %d", id)
						}
						seen[id] = true
					}
				}
				if msg, ok := pk.(*packet.Text); ok {
					if mode == "slow-mobile" && want == "second" && count != 2*pendingMoves {
						t.Fatalf("received %d of %d queued events", count, 2*pendingMoves)
					}
					if msg.Message != want {
						t.Fatalf("out of order: %q", msg.Message)
					}
					break
				}
			}
		}
		if mode == "managed" {
			if len(sounds) != 2 || sounds[0].SoundType != packet.SoundEventStep || sounds[0].ExtraData != 123 || sounds[1].SoundType != "synthetic" || sounds[1].ExtraData != 456 {
				t.Fatal("pending sounds lost or reordered")
			}
			if err := client.WritePacket(&packet.LevelSoundEvent{SoundType: packet.SoundEventNote, ExtraData: 789}); err != nil {
				t.Fatal(err)
			}
			if err := client.Flush(); err != nil {
				t.Fatal(err)
			}
			select {
			case ok := <-heard:
				if !ok {
					t.Fatal("changed client sound")
				}
			case <-ctx.Done():
				t.Fatal("missing client sound")
			}
		}
	}
	started := waitForSessionObservation(t, ctx, a, false)
	if started.XUID != "12345" {
		t.Error("proxy did not record the joined identity")
	}
	if started.Language != "es-MX" || started.DeviceOS != protocol.DeviceAndroid || started.ClientVersion != protocol.CurrentVersion || started.MemoryTier != 4 {
		t.Errorf("proxy did not record the client's login dimensions: language=%q device=%v version=%q memoryTier=%d",
			started.Language, started.DeviceOS, started.ClientVersion, started.MemoryTier)
	}
	// Exercise the Bedrock leave message before tearing down the socket and
	// listener so the observation cannot be caused by test shutdown.
	if err := client.WritePacket(&packet.Disconnect{}); err != nil {
		t.Fatal(err)
	}
	if err := client.Flush(); err != nil {
		t.Fatal(err)
	}
	ended := waitForSessionObservation(t, ctx, a, true)
	if ended.SessionID != started.SessionID {
		t.Fatal("proxy did not close the same connection record")
	}
	_ = direct.Close()
	<-listenerDone
	sessions.Wait()

	report := srv.joins.snapshot(srv.Name, time.Now())
	if mode == "managed" && (!reflect.DeepEqual(report.ClientSounds, map[string]uint64{"note": 1}) || !reflect.DeepEqual(report.BackendSounds, map[string]uint64{"step": 1, "other": 1})) {
		t.Fatal("sound read counts mixed or replayed twice")
	}
	join := report.Transports[transport]
	if join.PackNegotiationsStarted != 1 || join.Accepted != 1 || join.InFlight != 0 ||
		join.Outcomes["joined"] != 1 || join.SessionsEnded != 1 {
		t.Fatalf("unexpected join metrics for %s: %+v", transport, join)
	}
	for _, phase := range joinPhaseNames {
		histogram, ok := join.LatencyMS[phase]
		var count uint64
		for _, bucket := range histogram {
			count += bucket
		}
		if !ok || count != 1 {
			t.Errorf("join phase %s count = %d, want 1", phase, count)
		}
	}
}

func waitForSessionObservation(t *testing.T, ctx context.Context, activity *gameActivity, ended bool) gameSession {
	t.Helper()
	for {
		observed := activity.sample(time.Now(), false).Sessions
		if len(observed) == 1 && (observed[0].EndedAt != nil) == ended {
			return observed[0]
		}
		select {
		case <-ctx.Done():
			t.Fatalf("proxy did not record the expected session state (ended=%t)", ended)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Supply an identity after the test's offline login. The production listener
// verifies Xbox authentication before delivering the same identity interface.
type activityFixtureListener struct{ Listener }

func (l activityFixtureListener) Accept() (session.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return activityFixtureConn{conn.(*minecraft.Conn)}, nil
}

func (l activityFixtureListener) Disconnect(conn session.Conn, reason string) error {
	return l.Listener.Disconnect(conn.(activityFixtureConn).Conn, reason)
}

type activityFixtureConn struct{ *minecraft.Conn }

func (c activityFixtureConn) IdentityData() login.IdentityData {
	id := c.Conn.IdentityData()
	id.XUID = "12345"
	return id
}
