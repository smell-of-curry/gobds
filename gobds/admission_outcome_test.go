package gobds

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/identity"
	"github.com/smell-of-curry/gobds/gobds/session"
)

// admissionConn implements only what a failing startGame touches.
type admissionConn struct {
	session.Conn
	ctx   context.Context
	drop  context.CancelFunc
	in    chan packet.Packet
	start func(context.Context) error
	spawn error
}

func (c *admissionConn) Context() context.Context { return c.ctx }

func (c *admissionConn) Close() error { c.drop(); return nil }

func (c *admissionConn) GameData() minecraft.GameData {
	return minecraft.GameData{EntityUniqueID: -123}
}

func (c *admissionConn) IdentityData() login.IdentityData {
	return login.IdentityData{DisplayName: "Telemetry", XUID: "12345"}
}

func (c *admissionConn) StartGameContext(ctx context.Context, _ minecraft.GameData) error {
	return c.start(ctx)
}

func (c *admissionConn) DoSpawnContext(context.Context) error { return c.spawn }

func (c *admissionConn) ReadPacket() (packet.Packet, error) {
	select {
	case pk := <-c.in:
		return pk, nil
	case <-c.ctx.Done():
		return nil, net.ErrClosed
	}
}

func TestStartupOutcomeFollowsFirstCause(t *testing.T) {
	synthetic := errors.New("synthetic failure")
	untilCancelled := func(ctx context.Context) error { <-ctx.Done(); return context.Cause(ctx) }
	for _, tt := range []struct {
		name        string
		want        joinOutcome
		arrange     func(client, upstream *admissionConn)
		verify      bool
		readyStatus int
		dropOnReady bool
		timeout     time.Duration
		stopped     bool
		unmanaged   bool
	}{
		{name: "client closed", want: joinManagedClientClosed, arrange: func(c, _ *admissionConn) {
			c.start = func(context.Context) error { c.drop(); return net.ErrClosed }
		}},
		{name: "client start error", want: joinClientSpawnFailed, arrange: func(c, _ *admissionConn) {
			c.start = func(context.Context) error { return synthetic }
		}},
		{name: "upstream closed before verification", want: joinManagedIdentityFailed, arrange: func(_, u *admissionConn) { u.drop() }},
		{name: "native spawn error", want: joinBackendSpawnFailed, arrange: func(_, u *admissionConn) { u.spawn = synthetic }},
		{name: "ready rejected", want: joinManagedReadyFailed, verify: true, readyStatus: http.StatusConflict},
		{name: "upstream closed after ready", want: joinManagedAdmissionFailed, verify: true, dropOnReady: true},
		{name: "no challenge", want: joinManagedTimeout, timeout: 100 * time.Millisecond},
		{name: "backlog", want: joinManagedBacklogFull, arrange: func(_, u *admissionConn) {
			u.in = make(chan packet.Packet, maxTotalPrefix+1)
			for range cap(u.in) {
				u.in <- &packet.Text{TextType: packet.TextTypeRaw, Message: "packet"}
			}
		}},
		{name: "proxy stopping", want: joinManagedIdentityFailed, stopped: true},
		{name: "unmanaged unchanged", want: joinBothSpawnsFailed, unmanaged: true, arrange: func(_, u *admissionConn) { u.spawn = synthetic }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := func() *admissionConn {
				ctx, drop := context.WithCancel(t.Context())
				return &admissionConn{ctx: ctx, drop: drop, in: make(chan packet.Packet, 2), start: untilCancelled}
			}
			client, upstream := conn(), conn()
			if tt.arrange != nil {
				tt.arrange(client, upstream)
			}
			if tt.verify {
				f := newManagedFixture(t, "managed")
				challenge, _ := json.Marshal(f.challenge)
				upstream.in <- &packet.ScriptMessage{Identifier: identity.MessageID, Data: challenge}
				upstream.in <- &packet.ScriptMessage{Identifier: identity.VerifiedID, Data: f.ack}
				client.start = func(context.Context) error { return nil }
			}
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Phase string }
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Phase == "ready" {
					if tt.dropOnReady {
						upstream.drop()
					}
					if tt.readyStatus != 0 {
						w.WriteHeader(tt.readyStatus)
						return
					}
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer broker.Close()
			publisher, err := identity.New("GOLD", identity.Config{URL: broker.URL, Key: "test"})
			if err != nil {
				t.Fatal(err)
			}
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			srv := &Server{Log: log, IdentityPublisher: publisher}
			if tt.unmanaged {
				srv.IdentityPublisher = nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), cmp.Or(tt.timeout, 5*time.Second))
			defer cancel()
			if tt.stopped {
				cancel()
			}
			gb := &GoBDS{conf: &Config{Log: log}}
			s, got, err := gb.startGame(client, upstream, srv, ctx, &joinTimings{})
			if s != nil || err == nil || got != tt.want {
				t.Fatalf("outcome %s, want %s (err %v)", joinOutcomeNames[got], joinOutcomeNames[tt.want], err)
			}
		})
	}
}
