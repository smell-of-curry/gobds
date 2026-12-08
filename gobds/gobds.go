package gobds

import (
	"context"
	"errors"
	"fmt"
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

	var acceptWG sync.WaitGroup
	acceptWG.Add(len(srv.Listeners))
	for _, l := range srv.Listeners {
		go func(l Listener) {
			defer acceptWG.Done()
			gb.serveListener(srv, l, wg, ctx, activity)
		}(l)
	}
	acceptWG.Wait()
	cancel()
	wg.Wait()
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
func (gb *GoBDS) serveListener(srv *Server, l Listener, wg *sync.WaitGroup, ctx context.Context, activity *gameActivity) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			xuid := conn.IdentityData().XUID
			if gb.conf.DuplicateXUIDEnabled {
				if !srv.ReserveXUID(xuid) {
					_ = l.Disconnect(conn, "This account is already connected.")
					return
				}
				defer srv.ReleaseXUID(xuid)
			}

			s, err := gb.accept(conn, srv, ctx)
			if err != nil {
				_ = l.Disconnect(conn, err.Error())
				return
			}

			srv.AddSession(s)
			activityID := activity.start(xuid, conn.ClientData(), conn.RemoteAddr(), time.Now())
			srv.Log.Info("player connected", "name", conn.IdentityData().DisplayName)
			s.ReadPackets(ctx)
			activity.end(activityID, time.Now())
			srv.RemoveSession(s)
			srv.Log.Info("player disconnected", "name", conn.IdentityData().DisplayName)
		}()
	}
}

var errInvalidJoinPath = errors.New("you must join through the server hub to play")

// accept accepts new connection.
func (gb *GoBDS) accept(conn session.Conn, srv *Server, ctx context.Context) (*session.Session, error) {
	identityData := conn.IdentityData()
	if gb.conf.VPNService != nil {
		if reason, allowed := gb.handleVPN(conn.LocalAddr(), ctx); !allowed {
			return nil, errors.New(reason)
		}
	}
	if gb.conf.AuthenticationService != nil {
		response, err := gb.conf.AuthenticationService.AuthenticationOf(identityData.XUID, ctx)
		if err != nil {
			disconnectionMessage := err.Error()
			if errors.Is(err, authentication.ErrRecordNotFound) {
				disconnectionMessage = text.Colourf("<red>%s.</red>", errInvalidJoinPath.Error())
			}
			return nil, errors.New(disconnectionMessage)
		}
		if !response.Allowed {
			return nil, errInvalidJoinPath
		}
	}

	identityData = conn.IdentityData()
	clientData := conn.ClientData()
	clientData.SelfSignedID = selfSignedIDFromXUID(identityData.XUID)

	displayName := identityData.DisplayName
	if !gb.handleWhitelisted(displayName) {
		return nil, fmt.Errorf("you're not whitelisted")
	}
	if auth := gb.conf.AuthenticationService; auth != nil && !auth.Enabled {
		if !gb.handleSecureSlots(srv, displayName) {
			return nil, fmt.Errorf("the server is at full capacity")
		}
	}

	ctx2, cancel := context.WithTimeout(ctx, time.Minute)

	defer cancel()
	serverConn, err := srv.DialerFunc(identityData, clientData, ctx2)
	if err != nil {
		srv.Log.Error("error dialing connection", "err", err)
		return nil, fmt.Errorf("error dialing connection")
	}

	upstream, cleanup, err := prepareVoxelRegistry(conn, serverConn)
	if err != nil {
		_ = serverConn.Close()
		return nil, err
	}
	defer cleanup()
	return gb.startGame(conn, upstream, srv, ctx)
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

// startGame starts game for new connection.
func (gb *GoBDS) startGame(conn, serverConn session.Conn, srv *Server, ctx context.Context) (*session.Session, error) {
	gameData := serverConn.GameData()
	gameData.WorldSeed = 0
	gameData.ClientSideGeneration = false

	var failed atomic.Bool
	var g sync.WaitGroup
	g.Add(2)
	go func() {
		if err := conn.StartGameContext(ctx, gameData); err != nil {
			var disc minecraft.DisconnectError
			if ok := errors.As(err, &disc); !ok {
				gb.conf.Log.Error("start game failed", "err", err)
			}
			failed.Store(true)
		}
		g.Done()
	}()
	go func() {
		if err := serverConn.DoSpawnContext(ctx); err != nil {
			var disc minecraft.DisconnectError
			if ok := errors.As(err, &disc); !ok {
				gb.conf.Log.Error("spawn failed", "err", err)
			}
			failed.Store(true)
		}
		g.Done()
	}()
	g.Wait()

	if failed.Load() {
		_ = serverConn.Close()
		return nil, fmt.Errorf("failed to start game")
	}
	go srv.WriteItemRegistry(serverConn.GameData().Items)

	s := session.Config{
		Client: conn,
		Server: serverConn,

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
		Log:                gb.conf.Log,
	}.New()

	s.ForwardXUID(gb.conf.EncryptionKey)
	return s, nil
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
