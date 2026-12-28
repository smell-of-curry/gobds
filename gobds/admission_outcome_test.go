package gobds

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	ctx                    context.Context
	drop                   context.CancelFunc
	in                     chan packet.Packet
	start                  func(context.Context) error
	spawn                  error
	closeAfterVerification bool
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
	if c.closeAfterVerification && len(c.in) == 0 {
		c.drop()
	}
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
		name             string
		want             joinOutcome
		arrange          func(client, upstream *admissionConn)
		verify           bool
		readyStatus      int
		dropOnReady      bool
		waitingForClient bool
		timeout          time.Duration
		stopped          bool
		unmanaged        bool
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
		{name: "upstream closed before client ready", want: joinManagedAdmissionFailed, verify: true, waitingForClient: true},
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
				if tt.waitingForClient {
					upstream.closeAfterVerification = true
				} else {
					client.start = func(context.Context) error { return nil }
				}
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
			var capture bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&capture, nil))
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
			if !tt.unmanaged {
				var row map[string]any
				for _, line := range strings.Split(strings.TrimSpace(capture.String()), "\n") {
					var record map[string]any
					if json.Unmarshal([]byte(line), &record) != nil {
						t.Fatal("malformed admission diagnostic")
					}
					if record["msg"] == "managed admission did not complete" {
						row = record
					}
				}
				if len(row) != 10 || row["outcome"] != joinOutcomeNames[tt.want] {
					t.Fatal("unexpected admission diagnostic shape")
				}
				switch tt.name {
				case "ready rejected":
					if row["first_signal"] != "broker_ready" || row["admission_stage"] != "ready_started" {
						t.Fatal("broker outcome masked by sibling")
					}
				case "upstream closed before client ready":
					if row["client_ready"] != false || row["admission_stage"] != "identity_verified" {
						t.Fatal("premature ready")
					}
				case "upstream closed after ready":
					if row["client_ready"] != true || (row["admission_stage"] != "ready_started" && row["admission_stage"] != "ready_delivered") {
						t.Fatal("missed ready exchange")
					}
				case "client closed":
					if row["first_signal"] != "client_close" {
						t.Fatal("backend cleanup claimed client closure")
					}
				}
				if tt.waitingForClient || tt.dropOnReady {
					if signal := row["first_signal"]; signal != "backend_close" && signal != "backend_read" {
						t.Fatal("client cleanup claimed backend closure")
					}
				}
			}
			if s != nil || err == nil || got != tt.want {
				t.Fatalf("outcome %s, want %s (err %v)", joinOutcomeNames[got], joinOutcomeNames[tt.want], err)
			}
		})
	}
}

func TestAdmissionFailureSnapshot(t *testing.T) {
	// The ready goroutine can return after failure reporting. A matching
	// addon acknowledgement is independent of the broker's reply.
	p := &pendingConn{verified: true, readyStep: new(atomic.Uint32)}
	if p.stage(true, false) != "identity_verified" || p.stage(true, true) != "client_ready" {
		t.Fatal("lost readiness boundary")
	}
	p.readyStep.Store(readyStarted)
	if p.stage(true, true) != "ready_started" {
		t.Fatal("missing broker attempt")
	}
	done := make(chan struct{})
	go func() { p.readyStep.Store(readyDelivered); close(done) }()
	stage := p.stage(true, true)
	if stage != "ready_started" && stage != "ready_delivered" {
		t.Fatal("torn progress")
	}
	<-done
	if p.stage(true, true) != "ready_delivered" {
		t.Fatal("missing successful broker delivery")
	}
	p.readyStep.Store(readyStarted)
	p.admitted = true
	if p.stage(true, true) != "admitted" {
		t.Fatal("matching admission masked by pending response")
	}
}

func TestAdmissionOriginUsesFirstSignal(t *testing.T) {
	ctx, drop := context.WithCancelCause(t.Context())
	drop(minecraft.DisconnectError("synthetic-private-kick"))
	backend := &admissionConn{ctx: ctx}
	transport := errors.New("synthetic-private-transport")
	for _, tc := range []struct {
		cause, spawn, read error
		want               string
	}{
		{errUpstreamClosed, nil, transport, "backend_disconnect"},
		{transport, nil, transport, "backend_read"},
		{transport, transport, nil, "backend_spawn"},
		{joinCause(joinManagedClientClosed), nil, transport, "client_close"},
		{joinCause(joinManagedReadyFailed), nil, transport, "broker_ready"},
		{context.DeadlineExceeded, nil, transport, "deadline"},
		{context.Canceled, nil, transport, "cancelled"},
		{errBacklogFull, nil, transport, "proxy_backlog"},
		{errors.New("synthetic-private-parent"), nil, transport, "unknown"},
	} {
		if admissionOrigin(tc.cause, backend, tc.spawn, tc.read) != tc.want {
			t.Errorf("wrong first signal, want %s", tc.want)
		}
	}
}
