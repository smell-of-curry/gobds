package gobds

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Only the disposable server changes packet order. The client is GoBDS's private dialer.
type scriptedBackend struct {
	minecraft.Protocol
	mode string
	mu   sync.Mutex
	seen []string
}

func (s *scriptedBackend) remember(label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, label)
}

func (s *scriptedBackend) ConvertToLatest(pk packet.Packet, c *minecraft.Conn) []packet.Packet {
	switch pk.(type) {
	case *packet.RequestChunkRadius:
		s.remember("request")
	case *packet.SetLocalPlayerAsInitialised:
		s.remember("init")
		if s.mode == "swallow-init" {
			return nil
		}
	}
	return s.Protocol.ConvertToLatest(pk, c)
}

func (s *scriptedBackend) ConvertFromLatest(pk packet.Packet, c *minecraft.Conn) []packet.Packet {
	spawn := func() packet.Packet { return &packet.PlayStatus{Status: packet.PlayStatusPlayerSpawn} }
	radius := func() packet.Packet { return &packet.ChunkRadiusUpdated{ChunkRadius: 16} }
	switch p := pk.(type) {
	case *packet.ItemRegistry:
		switch s.mode {
		case "no-registry":
			return nil
		case "early-spawn":
			return []packet.Packet{spawn(), pk}
		case "early-radius":
			return []packet.Packet{radius(), pk}
		}
	case *packet.ChunkRadiusUpdated:
		switch s.mode {
		case "no-radius", "early-radius", "no-ready":
			return nil
		case "reverse":
			return []packet.Packet{spawn(), pk}
		}
	case *packet.PlayStatus:
		if p.Status == packet.PlayStatusPlayerSpawn {
			switch s.mode {
			case "no-spawn", "early-spawn", "no-ready", "reverse":
				return nil
			}
		}
	}
	return s.Protocol.ConvertFromLatest(pk, c)
}

// Observe only server-side header classes in this synthetic fixture.
func (s *scriptedBackend) sent(h packet.Header, _ []byte, _, _ net.Addr) {
	switch h.PacketID {
	case packet.IDStartGame:
		s.remember("game")
	case packet.IDItemRegistry:
		s.remember("registry")
	case packet.IDChunkRadiusUpdated:
		s.remember("radius")
	case packet.IDPlayStatus:
		s.mu.Lock()
		if len(s.seen) > 0 {
			s.seen = append(s.seen, "spawn")
		}
		s.mu.Unlock()
	}
}

func TestPrivateDialSequence(t *testing.T) {
	const game = "settings,login,packs,stack,game"
	for _, tt := range []struct {
		mode, events, decoded string
		ok                    bool
	}{
		{"ordinary", "game,registry,request,radius,spawn,init", "", true},
		{"reverse", "game,registry,request,spawn,radius,init", "", true},
		{"no-registry", "game", game, false},
		{"no-ready", "game,registry,request", game + ",registry", false},
		{"no-radius", "game,registry,request,spawn", game + ",registry,spawn", false},
		{"no-spawn", "game,registry,request,radius", game + ",registry,radius", false},
		{"early-radius", "game,radius,registry,request,spawn", game + ",registry,spawn", false},
		{"early-spawn", "game,spawn,registry,request,radius", game + ",registry,radius", false},
		{"swallow-init", "game,registry,request,radius,spawn,init", "", true},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			cfg := UserConfig{}
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			srv := &Server{Name: "FIXTURE", Log: quiet, LocalAddress: "127.0.0.1:0"}
			script := &scriptedBackend{Protocol: minecraft.DefaultProtocol, mode: tt.mode}
			offline := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: quiet, AcceptedProtocols: []minecraft.Protocol{script}, PacketFunc: script.sent}
			l, err := cfg.netherNetListener(srv, offline, NetherNetConfig{PublicIP: "127.0.0.1"}, netherNetListenOpts{udpIP: net.ParseIP("127.0.0.1"), allowAnonymous: true, keyPath: t.TempDir() + "/fixture.pem"})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			addr := l.(netherNetListener).endpoint.tcp.Addr().String()
			serverCtx, stop := context.WithTimeout(t.Context(), 7*time.Second)
			defer stop()
			done := make(chan error, 1)
			go func() {
				b, err := l.Accept()
				if err == nil {
					defer b.Close()
					err = b.StartGameContext(serverCtx, minecraft.GameData{EntityUniqueID: -123, EntityRuntimeID: 1})
				}
				done <- err
				<-serverCtx.Done()
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 2300*time.Millisecond)
			defer cancel()
			observer := &privateDialProtocol{Protocol: minecraft.DefaultProtocol}
			ctx = context.WithValue(ctx, privateDialKey{}, observer)
			start := time.Now()
			conn, err := cfg.dialerFunc(addr, "nethernet", quiet)(login.IdentityData{DisplayName: "Synthetic"}, login.ClientData{}, ctx)
			result := observer.finish()
			elapsed := time.Since(start)
			if tt.ok {
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if err = conn.DoSpawnContext(ctx); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected a dial deadline, got %v", err)
			}
			if uint32(result)&sawDisconnect != 0 {
				t.Fatal("fabricated disconnect")
			}
			if (uint32(result)&convertedRadiusRequest != 0) != (tt.mode != "no-registry") {
				t.Fatal("radius request conversion boundary did not match registry")
			}
			want := tt.decoded
			if tt.ok {
				want = game + ",registry,radius,spawn"
			}
			if result.stages() != want {
				t.Fatalf("observed %s want %s", result.stages(), want)
			}
			t.Logf("dial_decoded=%s", result.stages())
			if tt.mode == "swallow-init" {
				// The client can finish the dial before the server accepts the final callback.
				select {
				case e := <-done:
					t.Fatalf("unexpected server completion: %v", e)
				case <-time.After(200 * time.Millisecond):
				}
				stop()
			}
			select {
			case err := <-done:
				if (err == nil) != (tt.ok && tt.mode != "swallow-init") {
					t.Fatalf("server completion: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("server wait did not finish")
			}
			script.mu.Lock()
			got := strings.Join(script.seen, ",")
			script.mu.Unlock()
			t.Logf("server_sequence=%s dial_completed=%v duration_ms=%d", got, tt.ok, elapsed.Milliseconds())
			if got != tt.events {
				t.Errorf("got %s want %s", got, tt.events)
			}
		})
	}
}
