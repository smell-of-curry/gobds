package gobds

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync/atomic"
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
	prefix        [][]packet.Packet
	counts        map[uint32]frameCount
	soundCounts   *session.LevelSoundCounts
	soundAttempts uint64
	size          byteCount
	held          int
	moves         int
	extra         int
	limit         string
	flush         func() error
	flushNext     bool
	drainErr      error

	// verified is written by the upstream reader and read after it exits.
	verified bool
	// Ready runs concurrently and can outlive the admission reader on cancellation.
	readyStep *atomic.Uint32
	admitted  bool
}

type frameCount struct {
	packets int
	bytes   byteCount
}

type byteCount int

func (b *byteCount) Write(p []byte) (int, error) { *b += byteCount(len(p)); return len(p), nil }
func (b *byteCount) WriteByte(byte) error        { *b++; return nil }

const (
	// Keep the old fast path for ordinary prefixes. Beyond that, charge
	// decoded storage as well as wire bytes. Motion packets still use their
	// fixed-size charge from the first packet onwards.
	ordinaryAllowance = 32768
	maxTotalPrefix    = 4 * ordinaryAllowance
	maxPrefixBytes    = 48 << 20
	moveStorage       = 128
	prefixPage        = 512
)

func (c *pendingConn) hold(pk packet.Packet) (err error) {
	// Count wire bytes without retaining a second copy. Bound the packet count
	// separately so many tiny packets cannot grow the queue indefinitely.
	defer func() {
		if recover() != nil {
			err = errors.New("invalid packet during admission")
		}
	}()
	before := c.size
	pk.Marshal(protocol.NewWriter(&c.size, 0))
	c.count(pk, c.size-before)
	moves, extra := c.moves, c.extra
	switch pk.(type) {
	case *packet.MoveActorDelta, *packet.MoveActorAbsolute:
		moves++
	default:
		if c.held-c.moves >= ordinaryAllowance {
			extra += decodedStorage(pk)
		}
	}
	switch {
	case c.size > maxPrefixBytes:
		c.limit = "wire_bytes"
	case int(c.size)+moves*moveStorage > maxPrefixBytes:
		c.limit = "move_storage"
	case c.held >= maxTotalPrefix:
		c.limit = "total_packets"
	case int(c.size)+moves*moveStorage+extra > maxPrefixBytes:
		c.limit = "decoded_storage"
	}
	if c.limit != "" {
		return errBacklogFull
	}
	if len(c.prefix) == 0 || len(c.prefix[len(c.prefix)-1]) == prefixPage {
		c.prefix = append(c.prefix, make([]packet.Packet, 0, prefixPage))
	}
	end := len(c.prefix) - 1
	c.prefix[end] = append(c.prefix[end], pk)
	c.moves, c.extra = moves, extra
	c.held++
	return nil
}

// Each page is replayed through the normal session handlers. Flush between
// pages so a large admission cannot create one oversized client batch.
func (c *pendingConn) ReadPacket() (packet.Packet, error) {
	if c.drainErr != nil {
		return nil, c.drainErr
	}
	if c.flushNext {
		c.flushNext = false
		if err := c.flush(); err != nil {
			// Do not retain or resume a partial replay after this client failed.
			c.prefix, c.flush, c.counts = nil, nil, nil
			c.drainErr = err
			return nil, err
		}
	}
	if len(c.prefix) == 0 {
		c.flush = nil
		return c.Conn.ReadPacket()
	}
	pk := c.prefix[0][0]
	c.prefix[0][0] = nil
	c.prefix[0] = c.prefix[0][1:]
	if len(c.prefix[0]) == 0 {
		c.prefix[0] = nil
		c.prefix = c.prefix[1:]
		c.flushNext = c.flush != nil
	}
	return pk, nil
}

// count gathers a bounded histogram of attempted packet sizes and IDs.
// The protocol header limits packet IDs to ten bits.
func (c *pendingConn) count(pk packet.Packet, n byteCount) {
	id := pk.ID()
	if sound, ok := pk.(*packet.LevelSoundEvent); ok {
		if c.soundCounts == nil {
			c.soundCounts = &session.LevelSoundCounts{}
		}
		c.soundCounts.Observe(sound)
		c.soundAttempts++
	}
	if c.counts == nil {
		c.counts = make(map[uint32]frameCount)
	}
	v := c.counts[id]
	v.packets++
	v.bytes += n
	c.counts[id] = v
}

// The client and backend completed admission. The prefix is still pending
// replay. Emit one aggregate record only for joins using the extra allowance.
func (c *pendingConn) logExtendedAdmission(log *slog.Logger) {
	if c.extra > 0 {
		log.Info("managed extended prefix admitted", "held_packets", c.held, "held_moves", c.moves,
			"held_extra_storage", c.extra, "attempted_body_bytes", int(c.size))
	}
}

// Report only aggregate sizes and packet IDs, never payloads or identities.
func (c *pendingConn) logBacklog(log *slog.Logger) {
	var byCount, byBytes uint32
	for id, v := range c.counts {
		if v.packets > c.counts[byCount].packets {
			byCount = id
		}
		if v.bytes > c.counts[byBytes].bytes {
			byBytes = id
		}
	}
	if sounds := c.soundCounts.Delta(); len(sounds) > 0 {
		log = log.With("pending_level_sounds", sounds)
	}
	log.Warn("managed backlog full", "limit", c.limit, "held_packets", c.held, "held_extra_storage", c.extra,
		"attempted_body_bytes", int(c.size), "held_moves", c.moves, "top_count_id", byCount,
		"top_count", c.counts[byCount].packets, "top_bytes_id", byBytes, "top_bytes", int(c.counts[byBytes].bytes))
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
	// The sender may unwind after the reader. Keep its tiny status separate
	// so reporting does not retain the queued packet prefix during cleanup.
	step := new(atomic.Uint32)
	c.readyStep = step
	sent := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-clientReady:
		}
		step.Store(readyStarted)
		err := p.Ready(ctx, a)
		if err == nil {
			step.Store(readyDelivered)
		}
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
		c.admitted = true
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

const (
	readyStarted uint32 = iota + 1
	readyDelivered
)

// Snapshot observed progress when reporting the failure. A matching addon
// acknowledgement may arrive before the concurrent broker reply.
func (c *pendingConn) stage(spawned, clientReady bool) string {
	switch {
	case !spawned:
		return "dialed"
	case !c.verified:
		return "backend_spawned"
	case c.admitted:
		return "admitted"
	}
	if c.readyStep != nil {
		switch c.readyStep.Load() {
		case readyDelivered:
			return "ready_delivered"
		case readyStarted:
			return "ready_started"
		}
	}
	if clientReady {
		return "client_ready"
	}
	return "identity_verified"
}

// Name the first cancellation signal. A backend close can also be observed
// by the reader. Never use the sibling's later close to infer the origin.
func admissionOrigin(cause error, upstream session.Conn, spawnErr, admissionErr error) string {
	switch {
	case errors.Is(cause, joinCause(joinManagedClientClosed)):
		return "client_close"
	case errors.Is(cause, joinCause(joinClientSpawnFailed)):
		return "client_spawn"
	case errors.Is(cause, joinCause(joinManagedReadyFailed)):
		return "broker_ready"
	case errors.Is(cause, errBacklogFull):
		return "proxy_backlog"
	case errors.Is(cause, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(cause, context.Canceled):
		return "cancelled"
	}
	var kick minecraft.DisconnectError
	if errors.Is(cause, errUpstreamClosed) {
		if live, ok := upstream.(connectionContext); ok && errors.As(context.Cause(live.Context()), &kick) {
			return "backend_disconnect"
		}
		return "backend_close"
	}
	switch {
	case errors.As(cause, &kick):
		return "backend_disconnect"
	case spawnErr != nil && errors.Is(cause, spawnErr):
		return "backend_spawn"
	case admissionErr != nil && errors.Is(cause, admissionErr):
		return "backend_read"
	}
	return "unknown"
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
