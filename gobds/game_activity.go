package gobds

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

const (
	activityFlushInterval = 5 * time.Second
	activityHeartbeat     = time.Minute
	activityRetryWindow   = 24 * time.Hour
	activityMaxBatch      = 250
	activityMaxClosed     = 10_000
	activityTimestamp     = "2006-01-02T15:04:05.000Z"
)

var (
	activityXUID          = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	activityLanguage      = regexp.MustCompile(`^[a-z]{2,3}(?:_[a-z]{2})?$`)
	activityClientVersion = regexp.MustCompile(`^[0-9]{1,4}(?:\.[0-9]{1,4}){2,4}$`)
)

type gameActivityConfig struct {
	endpoint         string
	token            string
	worlds           map[string]bool
	clientDimensions bool
	countryLookup    func(netip.Addr) string
	client           *http.Client
}

func gameActivityFromEnv(log *slog.Logger) *gameActivityConfig {
	endpoint := strings.TrimSpace(os.Getenv("GAME_SESSIONS_URL"))
	token := strings.TrimSpace(os.Getenv("GAME_SESSIONS_TOKEN"))
	rawWorlds := strings.TrimSpace(os.Getenv("GAME_SESSIONS_WORLDS"))
	if endpoint == "" && token == "" && rawWorlds == "" {
		return nil
	}
	worlds := make(map[string]bool)
	for _, world := range strings.Split(rawWorlds, ",") {
		if world = activityWorld(world); world != "" {
			worlds[world] = true
		}
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || token == "" || len(worlds) == 0 {
		log.Warn("game session reporting disabled: configure an HTTPS GAME_SESSIONS_URL, GAME_SESSIONS_TOKEN and GAME_SESSIONS_WORLDS")
		return nil
	}
	return &gameActivityConfig{
		endpoint: endpoint, token: token, worlds: worlds,
		clientDimensions: strings.EqualFold(strings.TrimSpace(os.Getenv("GAME_SESSIONS_CLIENT_DIMENSIONS")), "true"),
		client: &http.Client{
			Timeout: 3 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func activityWorld(name string) string {
	return strings.ToUpper(strings.TrimSpace(name))
}

type gameSession struct {
	SessionID     string            `json:"sessionId"`
	XUID          string            `json:"xuid"`
	World         string            `json:"world"`
	StartedAt     string            `json:"startedAt"`
	LastSeen      string            `json:"lastSeenAt"`
	EndedAt       *string           `json:"endedAt"`
	Language      string            `json:"language,omitempty"`
	DeviceOS      protocol.DeviceOS `json:"deviceOS,omitempty"`
	ClientVersion string            `json:"clientVersion,omitempty"`
	MemoryTier    int               `json:"memoryTier,omitempty"`
	Country       string            `json:"country,omitempty"`
}

type activityBatch struct {
	World      string        `json:"world"`
	ObservedAt string        `json:"observedAt"`
	Sessions   []gameSession `json:"sessions"`
	Heartbeat  bool          `json:"heartbeat,omitempty"`
}

type activitySession struct {
	gameSession
	ended    time.Time
	reported bool
}

// gameActivity tracks connections from both transports for one configured
// world. Reporting failures never block player admission or packet forwarding.
type gameActivity struct {
	config *gameActivityConfig
	log    *slog.Logger
	world  string

	mu       sync.Mutex
	sessions map[string]activitySession
	closed   int
	dropped  int

	// Owned by the reporting worker, which is stopped before the final flush.
	lastHeartbeat time.Time
}

func (c *gameActivityConfig) world(name string, log *slog.Logger) *gameActivity {
	name = activityWorld(name)
	if c == nil || !c.worlds[name] {
		return nil
	}
	return &gameActivity{config: c, log: log, world: name, sessions: make(map[string]activitySession)}
}

func (a *gameActivity) start(xuid string, client login.ClientData, remote net.Addr, now time.Time) string {
	if a == nil || !activityXUID.MatchString(xuid) {
		return ""
	}
	id := uuid.NewString()
	at := now.UTC().Format(activityTimestamp)
	observation := gameSession{SessionID: id, XUID: xuid, World: a.world, StartedAt: at, LastSeen: at}
	if a.config.clientDimensions {
		observation.Language = activityLanguageTag(client.LanguageCode)
		if client.DeviceOS >= protocol.DeviceAndroid && client.DeviceOS <= protocol.DeviceLinux {
			observation.DeviceOS = client.DeviceOS
		}
		if version := strings.TrimSpace(client.GameVersion); activityClientVersion.MatchString(version) {
			observation.ClientVersion = version
		}
		// The decoder uses zero for both an omitted value and an explicit tier 0.
		if client.MemoryTier > 0 && client.MemoryTier <= 4 {
			observation.MemoryTier = client.MemoryTier
		}
	}
	observation.Country = a.config.countryAt(remote)
	a.mu.Lock()
	a.sessions[id] = activitySession{gameSession: observation}
	a.mu.Unlock()
	return id
}

func activityLanguageTag(value string) string {
	normalized := normalizeLanguage(strings.TrimSpace(value))
	if !activityLanguage.MatchString(normalized) {
		return ""
	}
	language, region, hasRegion := strings.Cut(normalized, "_")
	if hasRegion {
		return language + "-" + strings.ToUpper(region)
	}
	return language
}

func (a *gameActivity) end(id string, now time.Time) {
	if id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, exists := a.sessions[id]
	if !exists || !s.ended.IsZero() {
		return
	}
	if a.closed >= activityMaxClosed {
		delete(a.sessions, id)
		a.dropped++
		return
	}
	s.ended = now
	at := now.UTC().Format(activityTimestamp)
	if at < s.LastSeen {
		at = s.LastSeen
	}
	s.LastSeen, s.EndedAt = at, &at
	a.sessions[id] = s
	a.closed++
}

func (a *gameActivity) sample(now time.Time, heartbeat bool) activityBatch {
	a.mu.Lock()
	defer a.mu.Unlock()
	observed := now.UTC().Format(activityTimestamp)
	batch := activityBatch{World: a.world, ObservedAt: observed, Sessions: []gameSession{}}
	for id, s := range a.sessions {
		if !s.ended.IsZero() && now.Sub(s.ended) > activityRetryWindow {
			delete(a.sessions, id)
			a.closed--
			a.dropped++
			continue
		}
		if s.LastSeen > batch.ObservedAt {
			batch.ObservedAt = s.LastSeen
		}
		if s.ended.IsZero() && heartbeat && observed > s.LastSeen {
			s.LastSeen = observed
			a.sessions[id] = s
		}
		if heartbeat || !s.reported || !s.ended.IsZero() {
			batch.Sessions = append(batch.Sessions, s.gameSession)
		}
	}
	if a.dropped > 0 {
		a.log.Warn("discarded undelivered game session closes", "count", a.dropped)
		a.dropped = 0
	}
	return batch
}

func (a *gameActivity) acknowledge(submitted []gameSession) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, sent := range submitted {
		current, exists := a.sessions[sent.SessionID]
		if !exists {
			continue
		}
		if sent.EndedAt != nil {
			delete(a.sessions, sent.SessionID)
			a.closed--
			continue
		}
		current.reported = true
		a.sessions[sent.SessionID] = current
	}
}

func (a *gameActivity) send(ctx context.Context, batch activityBatch) error {
	body, err := json.Marshal(batch)
	if err != nil {
		return fmt.Errorf("encode session observations")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.config.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build reporting request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.config.token)
	res, err := a.config.client.Do(req)
	if err != nil {
		return fmt.Errorf("send reporting request")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("reporting endpoint returned HTTP %d", res.StatusCode)
	}
	return nil
}

func (a *gameActivity) flush(ctx context.Context, now time.Time, allowHeartbeat bool) error {
	heartbeat := allowHeartbeat && now.Sub(a.lastHeartbeat) >= activityHeartbeat
	batch := a.sample(now, heartbeat)
	all := batch.Sessions
	for len(all) > 0 {
		length := min(len(all), activityMaxBatch)
		batch.Sessions = all[:length]
		if err := a.send(ctx, batch); err != nil {
			return err
		}
		a.acknowledge(batch.Sessions)
		all = all[length:]
	}
	if heartbeat {
		batch.Sessions = []gameSession{}
		batch.Heartbeat = true
		if err := a.send(ctx, batch); err != nil {
			return err
		}
		a.lastHeartbeat = now
	}
	return nil
}

func (a *gameActivity) run(ctx context.Context) {
	ticker := time.NewTicker(activityFlushInterval)
	defer ticker.Stop()
	var lastLog time.Time
	for {
		now := time.Now()
		if err := a.flush(ctx, now, true); err != nil && ctx.Err() == nil && now.Sub(lastLog) >= time.Minute {
			a.log.Warn("game session reporting failed", "error", err)
			lastLog = now
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
