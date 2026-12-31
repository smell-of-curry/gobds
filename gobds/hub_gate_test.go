package gobds

import (
	"errors"
	"log/slog"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/smell-of-curry/gobds/gobds/service"
	"github.com/smell-of-curry/gobds/gobds/service/authentication"
	"github.com/smell-of-curry/gobds/gobds/session"
)

type gateConn struct {
	session.Conn
	xuid string
	addr net.Addr
}

func (c gateConn) IdentityData() login.IdentityData { return login.IdentityData{XUID: c.xuid} }
func (c gateConn) RemoteAddr() net.Addr             { return c.addr }

// raknetPeer returns the address of a new RakNet connection from one IP and port.
func raknetPeer() net.Addr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 50000} }

// netherNetPeer returns a fresh address on every call, as NetherNet does.
func netherNetPeer(id uint64) net.Addr { return &nethernet.Addr{NetworkID: "peer", ConnectionID: id} }

func gateWithHub(t *testing.T, replies ...string) *hubGate {
	t.Helper()
	hub := httptest.NewServer(hubReplies(replies...))
	t.Cleanup(hub.Close)
	return newHubGate(authentication.NewService(slog.Default(), service.Config{URL: hub.URL, Enabled: true}))
}

func TestHubApprovalCoversOnlyItsConnection(t *testing.T) {
	gone, down := authentication.ErrRecordExpired, errors.New("hub down")
	address := raknetPeer()
	for _, tc := range []struct {
		name  string
		login net.Addr
		conn  gateConn
		reply error
		want  bool
	}{
		{"same RakNet connection", address, gateConn{xuid: "1", addr: address}, gone, true},
		{"ticket already cleaned up", address, gateConn{xuid: "1", addr: address}, authentication.ErrRecordNotFound, true},
		{"later connection from the same port", raknetPeer(), gateConn{xuid: "1", addr: raknetPeer()}, gone, false},
		{"another account", address, gateConn{xuid: "2", addr: address}, gone, false},
		{"same NetherNet connection", netherNetPeer(7), gateConn{xuid: "1", addr: netherNetPeer(7)}, gone, true},
		{"another NetherNet connection", netherNetPeer(7), gateConn{xuid: "1", addr: netherNetPeer(8)}, gone, false},
		{"another transport", netherNetPeer(7), gateConn{xuid: "1", addr: address}, gone, false},
		{"hub unreachable afterwards", address, gateConn{xuid: "1", addr: address}, down, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, srv := gateWithHub(t, "valid"), &Server{}
			if _, ok := gate.allow(srv, joinRakNet, tc.login, "1"); !ok {
				t.Fatal("valid ticket refused at login")
			}
			if got := gate.settle(srv, tc.conn, tc.reply); got != tc.want {
				t.Fatalf("approval covered the connection: %v, want %v", got, tc.want)
			}
			if gate.settle(srv, tc.conn, tc.reply) {
				t.Fatal("approval was used twice")
			}
		})
	}
}

func TestHubApprovalAllowsOneEntryPerTicket(t *testing.T) {
	gate, srv := gateWithHub(t, "valid"), &Server{}
	gone := authentication.ErrRecordExpired
	first := gateConn{xuid: "1", addr: raknetPeer()}
	held := gateConn{xuid: "1", addr: raknetPeer()}

	// A second connection held back during its packs cannot be used after the
	// first was let in on the same ticket.
	gate.allow(srv, joinRakNet, first.addr, "1")
	gate.allow(srv, joinRakNet, held.addr, "1")
	if gate.settle(srv, first, nil) {
		t.Fatal("a live ticket needs no approval")
	}
	if gate.settle(srv, held, gone) {
		t.Fatal("held connection entered on a ticket that was already used")
	}
	// Nor can one opened afterwards, while the used ticket is still live.
	gate.allow(srv, joinRakNet, held.addr, "1")
	if gate.settle(srv, held, gone) {
		t.Fatal("used ticket earned a new approval")
	}
	// Once that ticket must have run out, a yes means a new one.
	gate.approvals["1"] = hubApproval{until: time.Now()}
	gate.allow(srv, joinRakNet, held.addr, "1")
	if !gate.settle(srv, held, gone) {
		t.Fatal("new ticket earned no approval")
	}
}

func TestHubApprovalReplacedByNewLogin(t *testing.T) {
	gate, srv := gateWithHub(t, "valid"), &Server{}
	first, second := gateConn{xuid: "1", addr: raknetPeer()}, gateConn{xuid: "1", addr: raknetPeer()}
	gate.allow(srv, joinRakNet, first.addr, "1")
	gate.allow(srv, joinRakNet, second.addr, "1")
	if gate.settle(srv, first, authentication.ErrRecordExpired) {
		t.Fatal("approval of a replaced login still worked")
	}
	if !gate.settle(srv, second, authentication.ErrRecordExpired) {
		t.Fatal("refusing the old connection took the new one's approval")
	}
}

// NetherNet clients pick their own connection ID, so a new connection can look
// like the one it replaced.
func TestHubApprovalForgottenWhenNextLoginIsUndecided(t *testing.T) {
	gate, srv := gateWithHub(t, "valid", "error"), &Server{}
	for range 2 {
		if _, ok := gate.allow(srv, joinNetherNet, netherNetPeer(7), "1"); !ok {
			t.Fatal("login refused without a clear answer")
		}
	}
	if gate.settle(srv, gateConn{xuid: "1", addr: netherNetPeer(7)}, authentication.ErrRecordExpired) {
		t.Fatal("undecided login used the approval of an earlier one")
	}
}

func TestHubApprovalRunsOutAndIsRemoved(t *testing.T) {
	gate, srv := gateWithHub(t, "valid"), &Server{}
	conn := gateConn{xuid: "1", addr: raknetPeer()}
	gate.allow(srv, joinRakNet, conn.addr, "1")
	if left := time.Until(gate.approvals["1"].until); left > hubApprovalLimit || left < hubApprovalLimit-time.Minute {
		t.Fatalf("approval lasts %v", left)
	}
	gate.approvals["1"] = hubApproval{addr: conn.addr, until: time.Now()}
	if gate.settle(srv, conn, authentication.ErrRecordExpired) {
		t.Fatal("approval worked past its limit")
	}
	// Players who leave during the packs never settle. Later logins clear them.
	gate.approvals["2"] = hubApproval{addr: raknetPeer(), until: time.Now()}
	gate.allow(srv, joinRakNet, conn.addr, "1")
	if _, kept := gate.approvals["2"]; kept || len(gate.approvals) != 1 {
		t.Fatalf("kept %d approvals, want 1", len(gate.approvals))
	}
}
