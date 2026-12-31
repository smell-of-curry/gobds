package gobds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/service"
	"github.com/smell-of-curry/gobds/gobds/service/authentication"
	"github.com/smell-of-curry/gobds/gobds/session"
)

type transferTicketConn struct{ session.Conn }

func (transferTicketConn) IdentityData() login.IdentityData {
	return login.IdentityData{XUID: "12345"}
}

func TestHubTicketOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   joinOutcome
	}{
		{"missing", http.StatusNotFound, joinHubAuthDenied},
		{"expired", http.StatusGone, joinHubAuthDenied},
		{"invalid service reply", http.StatusOK, joinHubAuthFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer hub.Close()
			auth := authentication.NewService(slog.Default(), service.Config{URL: hub.URL, Enabled: true})
			proxy := GoBDS{conf: &Config{AuthenticationService: auth}}
			outcome, err := proxy.admit(transferTicketConn{}, &Server{}, context.Background())
			if outcome != tc.want || err == nil || !strings.Contains(err.Error(), "server hub") || strings.Contains(err.Error(), "12345") {
				t.Fatalf("expected safe Hub response with outcome %v, got %v and %v", tc.want, outcome, err)
			}
		})
	}
}

// hubReplies answers one request per entry and repeats the last one. "slow"
// holds the reply until the proxy gives up on it.
func hubReplies(replies ...string) http.HandlerFunc {
	var asked atomic.Int64
	return func(w http.ResponseWriter, r *http.Request) {
		reply := replies[min(int(asked.Add(1)), len(replies))-1]
		switch reply {
		case "valid":
			_, _ = io.WriteString(w, `{"allowed":true}`)
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"reason":"no player found"}`)
		case "expired":
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"reason":"request expired"}`)
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
		case "stray 404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"no such route"}`)
		case "slow":
			<-r.Context().Done()
		}
	}
}

// hubProxy is one world behind the proxy's real listener and accept loop. Its
// backend always fails to dial, so "error dialing connection" means the player
// passed every access check.
type hubProxy struct {
	srv       *Server
	transport joinTransport
	asked     atomic.Int64
	dial      func(context.Context, minecraft.Dialer) (*minecraft.Conn, error)
}

const passedAccessChecks = "error dialing connection"

func startHubProxy(t *testing.T, transport joinTransport, hub http.HandlerFunc, configure func(*UserConfig)) *hubProxy {
	t.Helper()
	p := &hubProxy{transport: transport}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.asked.Add(1)
		hub(w, r)
	}))
	t.Cleanup(service.Close)

	dir := t.TempDir()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	var c UserConfig
	c.Resources.CommandPath = filepath.Join(dir, "commands.json")
	pack := filepath.Join(dir, "world.mcpack")
	for file, data := range map[string][]byte{c.Resources.CommandPath: []byte("{}"), pack: archiveFixture(t, 1)} {
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c.Network.Servers = []ServerConfig{{Name: "FIXTURE", LocalAddress: "127.0.0.1:0", UseServerPacks: true, Packs: []PackConfig{{Path: pack}}}}
	c.AuthenticationService.Enabled = true
	c.AuthenticationService.URL = service.URL
	c.DuplicateXUID.Enabled = true
	if configure != nil {
		configure(&c)
	}
	conf, err := c.Config(quiet)
	if err != nil {
		t.Fatal(err)
	}
	p.srv = conf.Servers[0]
	p.srv.DialerFunc = func(login.IdentityData, login.ClientData, context.Context) (session.Conn, error) {
		return nil, errors.New("fixture backend")
	}
	offers, _, err := c.serverPacks(c.Network.Servers[0], quiet)
	if err != nil {
		t.Fatal(err)
	}
	cfg := c.listenConfig(p.srv, offers, transport)
	cfg.AuthenticationDisabled = true

	var l Listener
	if transport == joinNetherNet {
		l, err = c.netherNetListener(p.srv, cfg, NetherNetConfig{PublicIP: "127.0.0.1"}, netherNetListenOpts{
			udpIP: net.ParseIP("127.0.0.1"), allowAnonymous: true, keyPath: filepath.Join(dir, "fixture.pem"),
		})
		if err != nil {
			t.Fatal(err)
		}
		api := loopbackNetherNetAPI(t)
		url := "http://" + l.(netherNetListener).endpoint.tcp.Addr().String()
		p.dial = func(ctx context.Context, d minecraft.Dialer) (*minecraft.Conn, error) {
			return d.DialContextNetwork(ctx, minecraft.NetherNet{Signaling: endpoint.NewClient(), Dialer: nethernet.Dialer{API: api, DisableTrickleICE: true, Log: quiet}, Log: quiet}, url)
		}
	} else {
		raknet, err := cfg.Listen("raknet", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		l = listener{raknet}
		p.dial = func(ctx context.Context, d minecraft.Dialer) (*minecraft.Conn, error) {
			return d.DialContext(ctx, "raknet", raknet.Addr().String())
		}
	}
	var sessions sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&GoBDS{conf: &conf}).serveListener(p.srv, l, &sessions, context.Background(), nil, transport)
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		sessions.Wait()
	})
	return p
}

// join connects a client and returns the message it was disconnected with, and
// whether the proxy had offered it resource packs by then.
func (p *hubProxy) join(ctx context.Context, xuid string) (message string, offered bool) {
	var packs atomic.Bool
	conn, err := p.dial(ctx, minecraft.Dialer{
		ErrorLog:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		KeepXBLIdentityData: true,
		IdentityData:        login.IdentityData{DisplayName: "TestPeer", XUID: xuid},
		PacketFunc: func(header packet.Header, _ []byte, _, _ net.Addr) {
			if header.PacketID == packet.IDResourcePacksInfo {
				packs.Store(true)
			}
		},
	})
	if err == nil {
		err = conn.DoSpawnContext(ctx)
		_ = conn.Close()
	}
	var reason minecraft.DisconnectError
	if !errors.As(err, &reason) {
		return fmt.Sprintf("no message: %v", err), packs.Load()
	}
	return string(reason), packs.Load()
}

// counts returns the world's non-zero outcomes and Hub ticket counts as reported.
func (p *hubProxy) counts(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(p.srv.joins.snapshot("FIXTURE", time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Transports map[string]struct {
			Packs    int            `json:"pack_negotiations_started"`
			Outcomes map[string]int `json:"outcomes"`
			Tickets  map[string]int `json:"hub_tickets"`
		} `json:"transports"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	row := report.Transports[joinTransportNames[p.transport]]
	return fmt.Sprintf("packs:%d outcomes:%v tickets:%v", row.Packs, row.Outcomes, row.Tickets)
}

func TestHubTicketBeforePacks(t *testing.T) {
	const goToHub = "PokéBedrock server hub"
	for _, tc := range []struct {
		name    string
		replies []string
		disable bool
		online  bool // the account already holds a connection
		message string
		offered bool
		asked   int64
		counts  string
	}{
		{name: "missing", replies: []string{"missing"}, message: goToHub, asked: 1,
			counts: "packs:0 outcomes:map[] tickets:map[refused_before_packs_missing:1]"},
		{name: "expired", replies: []string{"expired"}, message: goToHub, asked: 1,
			counts: "packs:0 outcomes:map[] tickets:map[refused_before_packs_expired:1]"},
		{name: "valid", replies: []string{"valid"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[]"},
		{name: "ran out during packs", replies: []string{"valid", "expired"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[expired_during_packs:1]"},
		{name: "ran out and cleaned up during packs", replies: []string{"valid", "missing"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[expired_during_packs:1]"},
		{name: "hub slow at login", replies: []string{"slow", "valid"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[undecided_before_packs:1]"},
		{name: "hub error at login", replies: []string{"error", "valid"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[undecided_before_packs:1]"},
		{name: "404 that is not the hub's", replies: []string{"stray 404", "valid"}, message: passedAccessChecks, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[undecided_before_packs:1]"},
		{name: "undecided login still needs a ticket", replies: []string{"error", "missing"}, message: goToHub, offered: true, asked: 2,
			counts: "packs:1 outcomes:map[hub_auth_denied:1] tickets:map[undecided_before_packs:1]"},
		{name: "service disabled", replies: []string{"missing"}, disable: true, message: passedAccessChecks, offered: true, asked: 0,
			counts: "packs:1 outcomes:map[backend_dial_failed:1] tickets:map[]"},
		{name: "already connected keeps its own message", replies: []string{"missing"}, online: true, message: "This account is already connected.", offered: true, asked: 1,
			counts: "packs:1 outcomes:map[duplicate_xuid:1] tickets:map[]"},
	} {
		for _, transport := range []joinTransport{joinRakNet, joinNetherNet} {
			t.Run(tc.name+"/"+joinTransportNames[transport], func(t *testing.T) {
				p := startHubProxy(t, transport, hubReplies(tc.replies...), func(c *UserConfig) {
					c.AuthenticationService.Enabled = !tc.disable
				})
				t.Parallel() // Only after Config, which sets the process-wide command path.
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				if tc.online {
					p.srv.ReserveXUID("12345")
				}
				message, offered := p.join(ctx, "12345")
				if !strings.Contains(message, tc.message) || strings.Contains(message, "12345") {
					t.Errorf("player was told %q, want %q", message, tc.message)
				}
				if offered != tc.offered {
					t.Errorf("packs offered: %v, want %v", offered, tc.offered)
				}
				if asked := p.asked.Load(); asked != tc.asked {
					t.Errorf("hub was asked %d times, want %d", asked, tc.asked)
				}
				if counts := p.counts(t); counts != tc.counts {
					t.Errorf("got %s\nwant %s", counts, tc.counts)
				}
			})
		}
	}
}

// A player who drops during the packs and reconnects needs a ticket for the new
// connection. The approval of the dropped one does not carry over.
func TestHubTicketApprovalDoesNotFollowReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	p := startHubProxy(t, joinRakNet, hubReplies("valid", "error", "expired"), nil)

	dropped, drop := context.WithCancel(ctx)
	_, err := p.dial(dropped, minecraft.Dialer{
		KeepXBLIdentityData: true, IdentityData: login.IdentityData{DisplayName: "TestPeer", XUID: "12345"},
		PacketFunc: func(header packet.Header, _ []byte, _, _ net.Addr) {
			if header.PacketID == packet.IDResourcePacksInfo {
				drop()
			}
		},
	})
	if err == nil || p.asked.Load() != 1 {
		t.Fatalf("connection did not drop during its packs: %v", err)
	}
	if message, _ := p.join(ctx, "12345"); !strings.Contains(message, "server hub") {
		t.Fatalf("reconnect without a ticket was told %q", message)
	}
}

// One login waiting on the Hub must not hold up the others.
func TestHubTicketSlowAnswerHoldsNobodyElse(t *testing.T) {
	const others = 12
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	waiting, answered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p := startHubProxy(t, joinRakNet, func(w http.ResponseWriter, r *http.Request) {
		if path.Base(r.URL.Path) == "999" {
			once.Do(func() {
				close(waiting)
				defer close(answered)
				<-r.Context().Done()
			})
			return
		}
		_, _ = io.WriteString(w, `{"allowed":true}`)
	}, nil)

	slowCtx, stopSlow := context.WithCancel(ctx)
	slow := make(chan struct{})
	go func() {
		defer close(slow)
		p.join(slowCtx, "999")
	}()
	<-waiting
	var wg sync.WaitGroup
	for i := range others {
		wg.Go(func() {
			if message, _ := p.join(ctx, fmt.Sprint(1000+i)); message != passedAccessChecks {
				t.Errorf("player %d was told %q", i, message)
			}
		})
	}
	wg.Wait()
	select {
	case <-answered:
		t.Error("the other logins had to wait for the slow answer")
	default:
	}
	stopSlow()
	<-slow
}
