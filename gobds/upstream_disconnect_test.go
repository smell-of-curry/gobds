package gobds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/session"
)

type privateDialClient struct{ *admissionConn }

func (privateDialClient) ClientData() login.ClientData { return login.ClientData{} }

// A synthetic server substitutes a disconnect before selected spawn steps.
type closingPeer struct {
	minecraft.Protocol
	at string
	dc *packet.Disconnect
}

func (p closingPeer) ConvertFromLatest(pk packet.Packet, c *minecraft.Conn) []packet.Packet {
	if p.at == "radius" && pk.ID() == packet.IDChunkRadiusUpdated {
		return []packet.Packet{p.dc}
	}
	if p.at == "registry" && pk.ID() == packet.IDItemRegistry {
		return []packet.Packet{p.dc}
	}
	if x, ok := pk.(*packet.PlayStatus); ok && p.at == "spawn" && x.Status == packet.PlayStatusPlayerSpawn {
		return []packet.Packet{p.dc}
	}
	return p.Protocol.ConvertFromLatest(pk, c)
}

func TestPrivateDialDisconnectWire(t *testing.T) {
	const early = "settings,login,packs,stack"
	const content = "synthetic-sensitive-message"
	const filtered = "synthetic-filtered-text"
	for _, tt := range []struct {
		name, transport, point string
		reason                 int32
		hidden                 bool
		text                   string
		wantCode               int32
		stages                 string
	}{
		{"blank", "nethernet", "early", packet.DisconnectReasonAsyncJoinTaskDenied, false, "", 118, early},
		{"hidden", "nethernet", "early", packet.DisconnectReasonStaleConnectionBeingReplaced, true, content, 88, early},
		{"visible", "nethernet", "early", packet.DisconnectReasonNotAuthenticated, false, content, 46, early},
		{"unknown", "nethernet", "early", packet.DisconnectReasonUnknown, false, "", 0, early},
		{"canonical-none", "nethernet", "registry", packet.DisconnectReasonNoReason, true, "", 40, early + ",game"},
		{"late", "nethernet", "spawn", packet.DisconnectReasonServerFull, false, content, 25, early + ",game,registry,radius"},
		{"registry-kick", "nethernet", "radius", packet.DisconnectReasonKicked, false, content, 55, early + ",game,registry"},
		{"reserved", "nethernet", "early", 89, false, "", -1, early},
		{"negative", "nethernet", "early", -1048576, true, "", -1, early},
		{"future", "nethernet", "early", 2147483647, false, content, -1, early},
		{"raknet-blank", "raknet", "early", packet.DisconnectReasonKicked, false, "", 55, early},
		{"transport-close", "nethernet", "bare", 0, false, "", 0, early},
		{"deadline", "nethernet", "silence", 0, false, "", 0, early},
	} {
		t.Run(tt.name, func(t *testing.T) {
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancel()
			cfg := UserConfig{}
			srv := &Server{Name: "FIXTURE", Log: quiet, LocalAddress: "127.0.0.1:0"}
			dc := &packet.Disconnect{Reason: tt.reason, HideDisconnectionScreen: tt.hidden, Message: tt.text}
			if tt.text != "" {
				dc.FilteredMessage = filtered
			}
			proto := closingPeer{Protocol: minecraft.DefaultProtocol, at: tt.point, dc: dc}
			offline := minecraft.ListenConfig{AuthenticationDisabled: true, ErrorLog: quiet, AcceptedProtocols: []minecraft.Protocol{proto}}
			var backend Listener
			var address string
			if tt.transport == "nethernet" {
				l, err := cfg.netherNetListener(srv, offline, NetherNetConfig{PublicIP: "127.0.0.1"}, netherNetListenOpts{udpIP: net.ParseIP("127.0.0.1"), allowAnonymous: true, keyPath: t.TempDir() + "/fixture.pem"})
				if err != nil {
					t.Fatal(err)
				}
				backend = l
				address = l.(netherNetListener).endpoint.tcp.Addr().String()
			} else {
				l, err := offline.Listen("raknet", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				backend = listener{l}
				address = l.Addr().String()
			}
			defer backend.Close()
			peerDone := make(chan bool, 1)
			go func() {
				c, e := backend.Accept()
				if e != nil {
					peerDone <- false
					return
				}
				b := c.(*minecraft.Conn)
				defer b.Close()
				switch tt.point {
				case "bare":
					_ = b.Close()
				case "silence":
				case "early":
					if b.WritePacket(dc) != nil || b.Flush() != nil {
						peerDone <- false
						return
					}
				default:
					if b.StartGameContext(ctx, minecraft.GameData{EntityUniqueID: -123, EntityRuntimeID: 1}) == nil {
						peerDone <- false
						return
					}
				}
				select {
				case <-b.Context().Done():
					peerDone <- true
				case <-ctx.Done():
					peerDone <- false
				}
			}()
			var out bytes.Buffer
			srv.Log = slog.New(slog.NewJSONHandler(&out, nil))
			dial := cfg.dialerFunc(address, tt.transport, quiet)
			hasDisconnect := tt.point != "bare" && tt.point != "silence"
			srv.DialerFunc = func(id login.IdentityData, data login.ClientData, dcx context.Context) (session.Conn, error) {
				id.XUID = "" // offline peer, as in the existing GoBDS admission fixtures
				if tt.point == "silence" {
					var end context.CancelFunc
					dcx, end = context.WithTimeout(dcx, 1700*time.Millisecond)
					defer end()
				}
				c, e := dial(id, data, dcx)
				var cause minecraft.DisconnectError
				if errors.As(e, &cause) != hasDisconnect {
					t.Error("disconnect classification changed")
				}
				if hasDisconnect {
					want := tt.text
					if tt.hidden {
						want = ""
					}
					if string(cause) != want {
						t.Error("transport error changed")
					}
				}
				return c, e
			}
			front := privateDialClient{&admissionConn{ctx: ctx}}
			proxy := &GoBDS{conf: &Config{Log: quiet}}
			timings := &joinTimings{}
			sess, outcome, err := proxy.accept(front, srv, ctx, timings)
			wantOutcome := joinBackendDialFailed
			if tt.point == "silence" {
				wantOutcome = joinBackendDialTimeout
			}
			if sess != nil || err == nil || err.Error() != "error dialing connection" || outcome != wantOutcome || !timings[joinAdmission].observed || timings[joinBackendDial].observed {
				t.Fatal("changed admission result")
			}
			select {
			case ok := <-peerDone:
				if !ok {
					t.Fatal("server did not observe expected exit")
				}
			case <-ctx.Done():
				t.Fatal("peer exit timeout")
			}
			var row map[string]any
			if bytes.Count(out.Bytes(), []byte("\n")) != 1 || json.Unmarshal(out.Bytes(), &row) != nil {
				t.Fatal("wrong number of records")
			}
			_, reason := row["disconnect_reason"]
			_, hidden := row["disconnect_hidden"]
			if row["dial_decoded"] != tt.stages || reason != hasDisconnect || hidden != hasDisconnect {
				t.Fatal("wrong decoded milestones or flags")
			}
			if hasDisconnect && (row["disconnect_reason"] != float64(tt.wantCode) || row["disconnect_hidden"] != tt.hidden) {
				t.Fatal("incorrect safe enum or hidden flag")
			}
			fixed := joinOutcomeNames[outcome]
			if tt.point == "silence" {
				fixed = context.DeadlineExceeded.Error()
			}
			if row["err"] != fixed || row["msg"] != "error dialing connection" {
				t.Fatal("unsafe error classification")
			}
			row["time"] = nil // Clock digits are not user data.
			observed, encodeErr := json.Marshal(row)
			if encodeErr != nil {
				t.Fatal("unexpected diagnostic shape")
			}
			for _, private := range []string{content, filtered, "127.0.0.1", address, "Telemetry", "12345"} {
				if bytes.Contains(observed, []byte(private)) {
					t.Fatal("unsafe value in log")
				}
			}
			wantFields := 5
			if hasDisconnect {
				wantFields += 3
				if row["radius_request_converted"] != (tt.point == "spawn" || tt.point == "radius") {
					t.Fatal("unexpected outbound radius conversion")
				}
			}
			if len(row) != wantFields {
				t.Fatal("unexpected diagnostic field")
			}
			t.Logf("outcome=%s decoded=%s bounded_reason=%v hidden=%v", joinOutcomeNames[outcome], tt.stages, row["disconnect_reason"], row["disconnect_hidden"])
		})
	}
}
