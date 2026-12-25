package gobds

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/smell-of-curry/gobds/gobds/identity"
	"github.com/smell-of-curry/gobds/gobds/session"
)

var (
	errBacklogFull    = errors.New("admission backlog full")
	errUpstreamClosed = errors.New("upstream closed")
)

// joinCause is a cancellation cause whose outcome is known where it happens.
type joinCause joinOutcome

func (c joinCause) Error() string { return joinOutcomeNames[c] }

// pendingConn has exactly one upstream reader. The normal packet handlers
// receive the entire non-identity prefix, in order, only after admission.
type pendingConn struct {
	session.Conn
	prefix []packet.Packet
	size   byteCount

	// verified is written by the upstream reader and read after it exits.
	verified bool
}

type byteCount int

func (b *byteCount) Write(p []byte) (int, error) { *b += byteCount(len(p)); return len(p), nil }
func (b *byteCount) WriteByte(byte) error        { *b++; return nil }

func (c *pendingConn) hold(pk packet.Packet) (err error) {
	// Count wire bytes without retaining a second copy. Bound the packet count
	// separately so many tiny packets cannot grow the queue indefinitely.
	defer func() {
		if recover() != nil {
			err = errors.New("invalid packet during admission")
		}
	}()
	pk.Marshal(protocol.NewWriter(&c.size, 0))
	if c.size > 48<<20 || len(c.prefix) >= 32768 {
		return errBacklogFull
	}
	c.prefix = append(c.prefix, pk)
	return nil
}

func (c *pendingConn) ReadPacket() (packet.Packet, error) {
	if len(c.prefix) == 0 {
		return c.Conn.ReadPacket()
	}
	pk := c.prefix[0]
	c.prefix[0] = nil
	c.prefix = c.prefix[1:]
	if len(c.prefix) == 0 {
		c.prefix = nil
	}
	return pk, nil
}

// Read from BDS even while the client is applying content. Do not run the
// client relay or release its buffered actions until the addon confirms load.
func (c *pendingConn) admit(ctx context.Context, fail context.CancelCauseFunc, p *identity.Publisher, auth login.IdentityData, clientReady <-chan struct{}) error {
	entity := strconv.FormatInt(c.GameData().EntityUniqueID, 10)
	var a identity.Assertion
	for {
		msg, err := c.nextIdentity(ctx)
		if err != nil {
			return err
		}
		if identity.Matches(msg, identity.VerifiedID, a) {
			break
		}
		if msg.Identifier != identity.MessageID {
			continue
		}
		candidate, ok := p.Decode(msg.Data, entity, auth.DisplayName, auth.XUID, time.Now())
		if !ok {
			continue
		}
		// The addon repeats its current challenge, then rotates it upon expiry.
		// Keep this binding even if the broker's HTTP reply was lost. Only the
		// backend, via its verified acknowledgement, can advance this exchange.
		a = candidate
		if err = p.Publish(ctx, a); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	c.verified = true
	return c.awaitAdmission(ctx, fail, p, a, clientReady)
}

func (c *pendingConn) awaitAdmission(ctx context.Context, fail context.CancelCauseFunc, p *identity.Publisher, a identity.Assertion, clientReady <-chan struct{}) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-clientReady:
		}
		err := p.Ready(ctx, a)
		// Record before Close so its echo cannot claim the outcome. A cancelled
		// context means something else already ended this exchange.
		if err != nil && ctx.Err() == nil {
			fail(joinCause(joinManagedReadyFailed))
		}
		sent <- err
	}()
	for {
		msg, err := c.nextIdentity(ctx)
		if err != nil {
			return err
		}
		if !identity.Matches(msg, identity.AdmittedID, a) {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-sent:
			return err
		}
	}
}

func (c *pendingConn) nextIdentity(ctx context.Context) (*packet.ScriptMessage, error) {
	for ctx.Err() == nil {
		pk, err := c.Conn.ReadPacket()
		if err != nil {
			return nil, err
		}
		if msg, ok := pk.(*packet.ScriptMessage); ok && identity.Reserved(msg.Identifier) {
			return msg, nil
		}
		if err = c.hold(pk); err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

type connectionContext interface{ Context() context.Context }

func watchClose(c session.Conn, cancel context.CancelFunc) func() bool {
	if live, ok := c.(connectionContext); ok {
		return context.AfterFunc(live.Context(), cancel)
	}
	return func() bool { return true }
}

func closed(c session.Conn) bool {
	live, ok := c.(connectionContext)
	return ok && live.Context().Err() != nil
}

// failure names a managed startup failure from its first cancellation cause.
// spawned reports whether the native backend spawn succeeded.
func (c *pendingConn) failure(cause error, spawned bool) joinOutcome {
	var known joinCause
	switch {
	case errors.As(cause, &known):
		return joinOutcome(known)
	case errors.Is(cause, errBacklogFull):
		return joinManagedBacklogFull
	case errors.Is(cause, context.DeadlineExceeded):
		return joinManagedTimeout
	case !spawned:
		return joinBackendSpawnFailed
	case !c.verified:
		return joinManagedIdentityFailed
	default:
		return joinManagedAdmissionFailed
	}
}

// Preserve a player-facing kick (e.g. moderation), never broker details.
func entryFailure(c session.Conn, err error) error {
	if live, ok := c.(connectionContext); ok && live.Context().Err() != nil {
		err = context.Cause(live.Context())
	}
	var kick minecraft.DisconnectError
	if errors.As(err, &kick) && kick != "" {
		return errors.New(string(kick))
	}
	return errors.New("connection verification failed. Please rejoin")
}
