package gobds

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/identity"
)

func TestNetherNetAdmission(t *testing.T) {
	for _, mode := range []string{"managed", "denied", "aborted"} {
		t.Run(mode, func(t *testing.T) { testGameActivityProxySession(t, "nethernet", mode) })
	}
}

type managedFixture struct {
	mode      string
	release   chan struct{}
	asserted  chan string
	ack       []byte
	challenge identity.Challenge
	publisher *identity.Publisher
}

func newManagedFixture(t *testing.T, mode string) *managedFixture {
	if mode == "" {
		return nil
	}
	f := &managedFixture{mode: mode, release: make(chan struct{}), asserted: make(chan string, 4)}
	f.challenge = identity.Challenge{Version: 1, Instance: "GOLD", BootID: "boot", SessionID: "session", EntityID: "-123", Name: "Telemetry", Nonce: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(15 * time.Second).UnixMilli()}
	f.ack, _ = json.Marshal(map[string]string{"nonce": f.challenge.Nonce, "sessionId": f.challenge.SessionID})
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			identity.Assertion
			Phase string `json:"phase"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Challenge != f.challenge || body.XUID != "12345" || r.Header.Get("Authorization") != "test" {
			t.Error("unbound broker request")
			w.WriteHeader(400)
			return
		}
		select {
		case f.asserted <- body.Phase:
		default:
			t.Error("unexpected broker requests")
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(svc.Close)
	var err error
	f.publisher, err = identity.New("GOLD", identity.Config{URL: svc.URL, Key: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Simulate a loading client by withholding completion of StartGame until
// verification. A publisher running only in the gameplay relay deadlocks here.
func (f *managedFixture) pauseClient(ctx context.Context) func(packet.Header, []byte, net.Addr, net.Addr) {
	return func(h packet.Header, _ []byte, _, _ net.Addr) {
		if h.PacketID == packet.IDStartGame {
			select {
			case <-ctx.Done():
			case <-f.release:
			}
		}
	}
}

func (f *managedFixture) script(ctx context.Context, b *minecraft.Conn, a *gameActivity) error {
	challenge, _ := json.Marshal(f.challenge)
	send := func(pk packet.Packet) error {
		if err := b.WritePacket(pk); err != nil {
			return err
		}
		return b.Flush()
	}
	phase := func(want string) error {
		select {
		case got := <-f.asserted:
			if got != want {
				return errors.New("wrong admission phase")
			}
			if len(a.sample(time.Now(), false).Sessions) > 0 {
				return errors.New("premature game session")
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := send(&packet.Text{TextType: packet.TextTypeRaw, Message: "first"}); err != nil {
		return err
	}
	if err := send(&packet.ScriptMessage{Identifier: identity.MessageID, Data: challenge}); err != nil {
		return err
	}
	if err := phase(""); err != nil {
		return err
	}
	if f.mode == "aborted" {
		if err := b.Close(); err != nil {
			return err
		}
		close(f.release)
		return nil
	}
	stale := []byte(`{"sessionId":"other","nonce":"wrong"}`)
	if err := send(&packet.ScriptMessage{Identifier: identity.VerifiedID, Data: stale}); err != nil {
		return err
	}
	if err := send(&packet.ScriptMessage{Identifier: identity.VerifiedID, Data: f.ack}); err != nil {
		return err
	}
	select {
	case <-f.asserted:
		return errors.New("published ready during client loading")
	case <-time.After(50 * time.Millisecond):
	}
	close(f.release)
	if err := phase("ready"); err != nil {
		return err
	}
	if f.mode == "denied" {
		if err := send(&packet.Disconnect{Message: "Admission denied"}); err != nil {
			return err
		}
		return b.Close()
	}
	if err := send(&packet.Text{TextType: packet.TextTypeRaw, Message: "second"}); err != nil {
		return err
	}
	if err := send(&packet.ScriptMessage{Identifier: identity.AdmittedID, Data: stale}); err != nil {
		return err
	}
	return send(&packet.ScriptMessage{Identifier: identity.AdmittedID, Data: f.ack})
}

func TestAdmissionPacketBudget(t *testing.T) {
	p := &pendingConn{size: 48 << 20}
	if p.hold(&packet.Text{TextType: packet.TextTypeRaw, Message: "last"}) == nil || len(p.prefix) != 0 {
		t.Fatal("accepted oversized backlog")
	}
}
