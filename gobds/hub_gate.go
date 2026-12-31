package gobds

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/smell-of-curry/gobds/gobds/service/authentication"
	"github.com/smell-of-curry/gobds/gobds/session"
)

const (
	// hubPrecheckTimeout bounds the Hub question asked during login. Past it
	// the player continues, and the check after the packs decides.
	hubPrecheckTimeout = 2500 * time.Millisecond
	// hubTicketLifetime mirrors the Hub's authentication.DefaultAuthDuration.
	hubTicketLifetime = 5 * time.Minute
	// hubApprovalLimit is how long after login an approval can stand in for a
	// ticket that ran out. 62 MB of packs fit at about 0.6 Mbit/s.
	hubApprovalLimit = 15 * time.Minute
)

// hubApproval is one account's entry in hubGate. A nil addr marks an account
// that was let in, so its ticket may still be live but earns no new approval.
type hubApproval struct {
	addr      net.Addr
	transport joinTransport
	until     time.Time
}

// hubGate asks the Hub about a login before its packs are offered. A yes is
// remembered for that one connection, so a ticket that runs out while the
// packs download does not refuse the player afterwards. All worlds share one
// gate because a Hub ticket names only the account, never the world.
type hubGate struct {
	auth *authentication.Service

	mu sync.Mutex
	// approvals holds at most one entry per authenticated XUID.
	approvals map[string]hubApproval
}

func newHubGate(auth *authentication.Service) *hubGate {
	return &hubGate{auth: auth, approvals: make(map[string]hubApproval)}
}

// allow decides whether a login may go on to the resource packs. It runs on the
// connection's own goroutine, never on the accept loop. Only the Hub's own "no
// ticket" refuses here. RakNet clients have not proven their key at this point,
// but Accept returns only connections that have, so nobody else can spend the
// approval.
func (g *hubGate) allow(srv *Server, transport joinTransport, addr net.Addr, xuid string) (string, bool) {
	if g == nil || !g.auth.Enabled {
		return "", true
	}
	g.forget(xuid)

	ctx, cancel := context.WithTimeout(context.Background(), hubPrecheckTimeout)
	defer cancel()
	err := g.auth.Precheck(xuid, ctx)
	switch {
	case err == nil:
		g.remember(xuid, hubApproval{addr: addr, transport: transport})
		return "", true
	case !errors.Is(err, authentication.ErrRecordNotFound):
		srv.joins.hubTicket(transport, hubTicketUndecided)
		return "", true
	case srv.xuidReserved(xuid):
		// The duplicate check comes before the Hub's and has its own message.
		return "", true
	}
	result := hubTicketRefusedMissing
	if errors.Is(err, authentication.ErrRecordExpired) {
		result = hubTicketRefusedExpired
	}
	srv.joins.hubTicket(transport, result)
	return errInvalidJoinPath.Error(), false
}

// forget drops an approval left by the account's previous login.
func (g *hubGate) forget(xuid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.approvals[xuid].addr != nil {
		delete(g.approvals, xuid)
	}
}

// remember approves one connection, unless the account was let in recently: the
// Hub would still say yes to the ticket that connection already used.
func (g *hubGate) remember(xuid string, approval hubApproval) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for id, entry := range g.approvals {
		if !now.Before(entry.until) {
			delete(g.approvals, id)
		}
	}
	if entry, ok := g.approvals[xuid]; ok && entry.addr == nil {
		return
	}
	approval.until = now.Add(hubApprovalLimit)
	g.approvals[xuid] = approval
}

// settle takes the Hub's answer after the packs and uses up the approval. It
// reports whether the approval replaces an answer that the ticket is gone.
func (g *hubGate) settle(srv *Server, conn session.Conn, answer error) bool {
	if g == nil || !g.auth.Enabled {
		return false
	}
	xuid, addr := conn.IdentityData().XUID, conn.RemoteAddr()
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	approval := g.approvals[xuid]
	own := sameConnection(approval.addr, addr)
	covered := own && now.Before(approval.until) && errors.Is(answer, authentication.ErrRecordNotFound)
	switch {
	case answer == nil || covered:
		g.approvals[xuid] = hubApproval{until: now.Add(hubTicketLifetime)}
	case own:
		delete(g.approvals, xuid)
	}
	if covered {
		srv.joins.hubTicket(approval.transport, hubTicketExpiredDuringPacks)
	}
	return covered
}

// sameConnection reports whether two remote addresses belong to one connection.
// NetherNet builds a new address per call, identified by its IDs. RakNet returns
// the same pointer for the life of a connection, which also tells apart a later
// connection from the same IP and port.
func sameConnection(a, b net.Addr) bool {
	if first, ok := a.(*nethernet.Addr); ok {
		second, ok := b.(*nethernet.Addr)
		return ok && first.NetworkID == second.NetworkID && first.ConnectionID == second.ConnectionID
	}
	return a != nil && a == b
}
