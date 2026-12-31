package gobds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/text"
	_ "github.com/smell-of-curry/gobds/gobds/block"
	"github.com/smell-of-curry/gobds/gobds/entity"
	"github.com/smell-of-curry/gobds/gobds/service/authentication"
	"github.com/smell-of-curry/gobds/gobds/service/vpn"
	"github.com/smell-of-curry/gobds/gobds/session"
)

// GoBDS ...
type GoBDS struct {
	conf *Config

	ctx    context.Context
	cancel context.CancelFunc

	started atomic.Pointer[time.Time]

	servers  []*Server
	activity *gameActivityConfig

	wg sync.WaitGroup
}

// New creates new GoBDS instance.
func (c *Config) New() (*GoBDS, error) {
	c.Log.Info("creating a new instance of gobds")
	ctx, cancel := context.WithCancel(context.Background())
	world.DefaultBlockRegistry.Finalize()
	session.SetupRuntimeIDs()

	gobds := &GoBDS{
		conf:     c,
		ctx:      ctx,
		cancel:   cancel,
		activity: gameActivityFromEnv(c.Log),
	}

	if len(c.Servers) == 0 {
		return nil, fmt.Errorf("start gobds: no servers configured")
	}
	gobds.servers = c.Servers

	return gobds, nil
}

// Listen ...
func (gb *GoBDS) Listen() error {
	t := time.Now()
	if !gb.started.CompareAndSwap(nil, &t) {
		return fmt.Errorf("start gobds: already started")
	}

	gb.conf.Log.Info("starting gobds", "mc-version", protocol.CurrentVersion)

	if gb.activity != nil {
		if db := openGameCountryDB(gb.conf.Log); db != nil {
			defer func() { _ = db.Close() }()
			gb.activity.countryLookup = func(ip netip.Addr) string { return lookupGameCountry(db, ip) }
		}
	}
	gb.wg.Add(len(gb.servers))
	for _, srv := range gb.servers {
		go gb.listen(srv)
	}

	gb.wg.Wait()
	gb.conf.Log.Info("proxy closed.", "uptime", time.Since(*gb.started.Load()).String())

	return nil
}

// listen handles a server and its sessions.
func (gb *GoBDS) listen(srv *Server) {
	wg := new(sync.WaitGroup)
	ctx, cancel := context.WithCancel(gb.ctx)
	defer cancel()

	srv.joins.startedAt = time.Now()
	if !gb.initServer(srv) {
		gb.wg.Done()
		return
	}
	go gb.claimFetching(srv)
	go gb.afkEvaluator(srv, ctx)

	activity := gb.activity.world(srv.Name, srv.Log)
	var activityDone chan struct{}
	if activity != nil {
		activityDone = make(chan struct{})
		go func() {
			defer close(activityDone)
			activity.run(ctx)
		}()
	}
	go func() {
		<-ctx.Done()
		srv.closeListeners()
	}()

	joinMetricsDone := make(chan struct{})
	go func() {
		defer close(joinMetricsDone)
		srv.joins.run(ctx, os.Stdout, srv.Name)
	}()

	var acceptWG sync.WaitGroup
	acceptWG.Add(len(srv.Listeners))
	for _, l := range srv.Listeners {
		go func(l Listener) {
			defer acceptWG.Done()
			gb.serveListener(srv, l, wg, ctx, activity, transportForListener(l))
		}(l)
	}
	acceptWG.Wait()
	cancel()
	wg.Wait()
	<-joinMetricsDone
	srv.joins.writeDelta(os.Stdout, srv.Name)
	if activity != nil {
		<-activityDone
		flushCtx, cancelFlush := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancelFlush()
		if err := activity.flush(flushCtx, time.Now(), false); err != nil {
			srv.Log.Warn("final game session report failed", "error", err)
		}
	}
	gb.wg.Done()
}

// serveListener accepts connections on one listener until it is closed.
func (gb *GoBDS) serveListener(srv *Server, l Listener, wg *sync.WaitGroup, ctx context.Context, activity *gameActivity, transport joinTransport) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}

		// Minecraft's listener returns after login and pack negotiation.
		acceptedAt := time.Now()
		srv.joins.accepted(transport)
		wg.Add(1)
		go func() {
			defer wg.Done()
			xuid := conn.IdentityData().XUID
			if gb.conf.DuplicateXUIDEnabled {
				if !srv.ReserveXUID(xuid) {
					srv.joins.finished(transport, joinDuplicateXUID, nil)
					_ = l.Disconnect(conn, "This account is already connected.")
					return
				}
				defer srv.ReleaseXUID(xuid)
			}

			var timings joinTimings
			s, outcome, err := gb.accept(conn, srv, ctx, &timings)
			if err == nil {
				timings.observe(joinAcceptedToReady, acceptedAt)
			}
			srv.joins.finished(transport, outcome, &timings)
			if err != nil {
				_ = l.Disconnect(conn, err.Error())
				return
			}

			srv.AddSession(s)
			activityID := activity.start(xuid, conn.ClientData(), conn.RemoteAddr(), time.Now())
			srv.Log.Info("player connected", "name", conn.IdentityData().DisplayName)
			s.ReadPackets(ctx)
			srv.joins.sessionEnded(transport)
			activity.end(activityID, time.Now())
			srv.RemoveSession(s)
			srv.Log.Info("player disconnected", "name", conn.IdentityData().DisplayName)
		}()
	}
}

// errInvalidJoinPath is shown to the player, before or after the packs.
var errInvalidJoinPath = errors.New(text.Colourf("<red>You need to join through the PokéBedrock server hub. " +
	"Open the hub from your server list, then choose your world there.</red>"))

// admit applies the proxy's access checks after the Minecraft login handshake.
func (gb *GoBDS) admit(conn session.Conn, srv *Server, ctx context.Context) (joinOutcome, error) {
	if gb.conf.VPNService != nil {
		if reason, allowed := gb.handleVPN(conn.LocalAddr(), ctx); !allowed {
			return joinVPNRejected, errors.New(reason)
		}
	}
	identityData := conn.IdentityData()
	if gb.conf.AuthenticationService != nil {
		response, err := gb.conf.AuthenticationService.AuthenticationOf(identityData.XUID, ctx)
		if srv.hubGate.settle(srv, conn, err) {
			// The Hub said yes to this same connection before the packs.
			response, err = &authentication.ResponseModel{Allowed: true}, nil
		}
		if errors.Is(err, authentication.ErrRecordNotFound) {
			return joinHubAuthDenied, errInvalidJoinPath
		}
		if err != nil {
			return joinHubAuthFailed, errors.New("could not verify your Hub transfer. Please rejoin through the server hub")
		}
		if !response.Allowed {
			return joinHubAuthDenied, errInvalidJoinPath
		}
	}

	displayName := identityData.DisplayName
	if !gb.handleWhitelisted(displayName) {
		return joinWhitelistRejected, fmt.Errorf("you're not whitelisted")
	}
	if auth := gb.conf.AuthenticationService; auth != nil && !auth.Enabled {
		if !gb.handleSecureSlots(srv, displayName) {
			return joinCapacityRejected, fmt.Errorf("the server is at full capacity")
		}
	}
	return joinSucceeded, nil
}

// accept admits and starts a post-login connection.
func (gb *GoBDS) accept(conn session.Conn, srv *Server, ctx context.Context, timings *joinTimings) (*session.Session, joinOutcome, error) {
	phaseStarted := time.Now()
	if outcome, err := gb.admit(conn, srv, ctx); err != nil {
		return nil, outcome, err
	}
	timings.observe(joinAdmission, phaseStarted)

	identityData := conn.IdentityData()
	clientData := conn.ClientData()
	clientData.SelfSignedID = selfSignedIDFromXUID(identityData.XUID)

	ctx2, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	phaseStarted = time.Now()
	observer := &privateDialProtocol{Protocol: minecraft.DefaultProtocol, backendSounds: &srv.joins.backendSounds}
	serverConn, err := srv.DialerFunc(identityData, clientData, context.WithValue(ctx2, privateDialKey{}, observer))
	result := observer.finish()
	if err != nil {
		outcome := joinBackendDialFailed
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx2.Err(), context.DeadlineExceeded) {
			outcome = joinBackendDialTimeout
		}
		result.logFailure(srv.Log, outcome)
		return nil, outcome, fmt.Errorf("error dialing connection")
	}
	timings.observe(joinBackendDial, phaseStarted)

	return gb.startGame(conn, serverConn, srv, ctx, timings)
}

// handleWhitelisted ensures that only whitelisted players can join.
func (gb *GoBDS) handleWhitelisted(displayName string) bool {
	if gb.conf.Whitelist == nil {
		return true
	}
	return gb.conf.Whitelist.Has(displayName)
}

// handleSecureSlots secures slots for some whitelisted players.
func (gb *GoBDS) handleSecureSlots(srv *Server, displayName string) bool {
	if gb.conf.Whitelist == nil {
		// We depend on the whitelist config to handle secured slots.
		return true
	}

	status := srv.StatusProvider.ServerStatus(-1, -1)
	current, limit := status.PlayerCount, status.MaxPlayers
	if current >= limit {
		return false
	}

	securedSlots := gb.conf.SecuredSlots
	securedLimit := limit - securedSlots
	if current < securedLimit {
		return true
	}
	return gb.conf.Whitelist.Has(displayName)
}

// handleVPN protects proxy from vpn/proxy users.
func (gb *GoBDS) handleVPN(netAddr net.Addr, ctx context.Context) (reason string, allowed bool) {
	addr, err := remoteAddrPort(netAddr)
	if err != nil {
		gb.conf.Log.Error("error resolving remote address", "address", netAddr.String(), "err", err)
		return "Invalid address format.", false
	}
	addrString := addr.Addr().String()
	if addrString == "127.0.0.1" || addrString == "0.0.0.0" || addrString == "localhost" {
		return "", true
	}

	m, err := gb.conf.VPNService.CheckIP(addrString, ctx)
	if err != nil {
		return err.Error(), false
	}
	if m.Status != vpn.StatusSuccess {
		return m.Message, false
	}
	return "VPN/Proxy connections are not allowed.", !m.Proxy
}

// startGame completes the backend spawn and client initialization in parallel.
func (gb *GoBDS) startGame(conn, serverConn session.Conn, srv *Server, ctx context.Context, timings *joinTimings) (*session.Session, joinOutcome, error) {
	gameData := serverConn.GameData()
	gameData.WorldSeed = 0
	gameData.ClientSideGeneration = false

	startupAt := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// The first cancellation cause owns the outcome; later sibling errors are echoes.
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	// A cancelled client must not leave an upstream player or an identity read behind.
	upstream := serverConn
	stop := context.AfterFunc(ctx, func() { _ = upstream.Close() })
	defer stop()
	defer watchClose(conn, func() { fail(joinCause(joinManagedClientClosed)) })()
	defer watchClose(serverConn, func() { fail(errUpstreamClosed) })()
	var clientErr, backendErr, admissionErr error
	ready := make(chan struct{})
	var pending *pendingConn
	if srv.IdentityPublisher != nil {
		pending = &pendingConn{Conn: serverConn}
	}

	var g sync.WaitGroup
	g.Add(2)
	go func() {
		defer g.Done()
		start := time.Now()
		clientErr = conn.StartGameContext(ctx, gameData)
		if clientErr != nil {
			cause := joinClientSpawnFailed
			if closed(conn) {
				cause = joinManagedClientClosed
			}
			fail(joinCause(cause))
		} else {
			close(ready)
		}
		recordSpawnTiming(timings, joinClientSpawn, start, clientErr, gb.conf.Log, "start game failed")
	}()
	go func() {
		defer g.Done()
		start := time.Now()
		backendErr = serverConn.DoSpawnContext(ctx)
		if backendErr != nil {
			fail(backendErr)
		}
		recordSpawnTiming(timings, joinBackendSpawn, start, backendErr, gb.conf.Log, "spawn failed")
		if backendErr != nil {
			return
		}
		if pending != nil {
			admissionErr = pending.admit(ctx, fail, srv.IdentityPublisher, conn.IdentityData(), ready)
			srv.joins.recordPendingSounds(pending.soundAttempts)
			if admissionErr != nil {
				fail(admissionErr)
			}
		}
	}()
	g.Wait()

	if ctx.Err() != nil {
		reason := errors.New("failed to start game")
		outcome := joinSpawnOutcome(clientErr, backendErr)
		if pending != nil {
			reason = entryFailure(serverConn, admissionErr)
			outcome = pending.failure(context.Cause(ctx), backendErr == nil)
			if outcome == joinManagedBacklogFull {
				pending.logBacklog(srv.Log)
			}
			srv.Log.Warn("managed admission did not complete", "outcome", joinOutcomeNames[outcome],
				"elapsed_ms", time.Since(startupAt).Milliseconds(), "backend_spawned", backendErr == nil,
				"client_ready", clientErr == nil, "identity_verified", pending.verified,
				"admission_stage", pending.stage(backendErr == nil, clientErr == nil),
				"first_signal", admissionOrigin(context.Cause(ctx), serverConn, backendErr, admissionErr))
		} else if outcome == joinSucceeded {
			outcome = joinBackendSpawnFailed
		}
		_ = serverConn.Close()
		return nil, outcome, reason
	}
	if pending != nil {
		pending.logExtendedAdmission(srv.Log)
		pending.counts = nil
		pending.soundCounts = nil
		if client, ok := conn.(interface{ Flush() error }); ok {
			pending.flush = client.Flush
		}
		serverConn = pending
	}
	go srv.WriteItemRegistry(serverConn.GameData().Items)

	s := session.Config{
		IdentityPublisher: srv.IdentityPublisher,
		Client:            conn,
		Server:            serverConn,

		AFKTimer:             gb.conf.AFKTimer,
		DisablePingIndicator: gb.conf.DisablePingIndicator,

		// EntityFactory must be per-session: each session has its own backend connection
		// and BDS issues runtime IDs scoped to that connection. Sharing this map between
		// sessions causes runtime-ID collisions where one session's lookup returns another
		// session's entity, swapping Pokémon/item names on SetActorData (issue #53).
		EntityFactory: entity.NewFactory(),
		ClaimFactory:  srv.ClaimFactory,
		Translations:  srv.Translations,

		Border:             gb.conf.Border,
		ClaimPrefilter:     gb.conf.ClaimPrefilter,
		ClaimDenyRendering: gb.conf.ClaimDenyRendering,
		Traffic:            gb.conf.TrafficProtection,
		TrafficMetrics:     srv.TrafficMetrics,
		ClientSounds:       &srv.joins.clientSounds,
		Log:                gb.conf.Log,
	}.New()

	return s, joinSucceeded, nil
}

func recordSpawnTiming(timings *joinTimings, phase joinPhase, start time.Time, err error, log *slog.Logger, message string) {
	if err == nil {
		timings.observe(phase, start)
		return
	}
	var disconnect minecraft.DisconnectError
	if !errors.As(err, &disconnect) {
		log.Error(message, "err", err)
	}
}

func joinSpawnOutcome(clientErr, backendErr error) joinOutcome {
	switch {
	case clientErr != nil && backendErr != nil:
		return joinBothSpawnsFailed
	case clientErr != nil:
		return joinClientSpawnFailed
	case backendErr != nil:
		return joinBackendSpawnFailed
	default:
		return joinSucceeded
	}
}

// Close closes all listeners.
func (gb *GoBDS) Close() error {
	gb.cancel()
	return nil
}

// CloseOnProgramEnd ...
func (gb *GoBDS) CloseOnProgramEnd() {
	c := make(chan os.Signal, 2)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-c
		_ = gb.Close()
	}()
}
