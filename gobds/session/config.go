// Package session provides session management and packet handling for the GoBDS proxy.
package session

import (
	"log/slog"
	"time"

	"github.com/smell-of-curry/gobds/gobds/claim"
	"github.com/smell-of-curry/gobds/gobds/entity"
	"github.com/smell-of-curry/gobds/gobds/identity"
	"github.com/smell-of-curry/gobds/gobds/infra"
	"github.com/smell-of-curry/gobds/gobds/util/area"
	"github.com/smell-of-curry/gobds/gobds/util/translator"
)

// Config ...
type Config struct {
	IdentityPublisher *identity.Publisher
	Client            Conn
	Server            Conn

	AFKTimer *infra.AFKTimer
	Border   *area.Area2D
	// DisablePingIndicator suppresses the ping chat packet. The zero value
	// keeps forwarding enabled for callers that construct Config directly.
	DisablePingIndicator bool

	ClaimPrefilter     bool
	ClaimDenyRendering bool
	Traffic            TrafficConfig
	TrafficMetrics     *TrafficMetrics
	ClientSounds       *LevelSoundCounts

	EntityFactory *entity.Factory
	ClaimFactory  *claim.Factory
	Translations  translator.MappedTranslations

	Log *slog.Logger
}

// New ...
func (c Config) New() *Session {
	s := &Session{
		identityPublisher: c.IdentityPublisher,
		client:            c.Client,
		server:            c.Server,

		afkTimer: c.AFKTimer,
		border:   c.Border,

		claimPrefilter:     c.ClaimPrefilter,
		claimDenyRendering: c.ClaimDenyRendering,

		entityFactory: c.EntityFactory,
		claimFactory:  c.ClaimFactory,
		translations:  c.Translations,

		close: make(chan struct{}),
		corrective: correctiveState{
			last: make(map[correctiveKey]time.Time),
		},
		clientSounds: c.ClientSounds,
		traffic:      newTrafficState(c.Traffic, c.TrafficMetrics),

		disablePingIndicator: c.DisablePingIndicator,
		lastForwardedPing:    -1,

		data: NewData(c.Client),
		log:  c.Log,
	}
	s.afk.lastMoveTime = time.Now()
	s.afk.lastPosition = c.Client.GameData().PlayerPosition
	s.registerHandlers()
	return s
}
