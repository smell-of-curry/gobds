package gobds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	trainerAdmissionPath    = "/service/transfers/admission"
	trainerAdmissionTimeout = 3 * time.Second
	trainerAdmissionMaxBody = 4096
)

var (
	trainerXUID    = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	trainerWorldID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

	errTrainerHeld        = errors.New("Your trainer is temporarily held for a world transfer. Please try again later.")
	errTrainerUnavailable = errors.New("Could not verify your trainer world. Please try again later.")
)

type trainerAdmissionRequest struct {
	World string `json:"world"`
	XUID  string `json:"xuid"`
}

type trainerAdmissionResponse struct {
	Allow *bool  `json:"allow"`
	To    string `json:"to"`
}

// trainerGate asks the website whether this authenticated XUID may enter a world.
// A nil gate is off. A configured gate fails closed.
type trainerGate struct {
	endpoint string
	token    string
	world    string
	multi    bool
	broken   bool
	client   *http.Client
	log      *slog.Logger
}

func trainerAdmissionFromEnv(log *slog.Logger, multi bool) *trainerGate {
	rawURL := strings.TrimSpace(os.Getenv("TRAINER_SERVICE_URL"))
	token := strings.TrimSpace(os.Getenv("TRAINER_PROXY_TOKEN"))
	world := trainerNormalizeWorld(os.Getenv("TRAINER_WORLD"))
	if rawURL == "" && token == "" && world == "" {
		return nil
	}
	gate := &trainerGate{
		token:  token,
		world:  world,
		multi:  multi,
		client: trainerHTTPClient(trainerAdmissionTimeout),
		log:    log,
	}
	endpoint, err := trainerAdmissionEndpoint(rawURL)
	if err != nil || token == "" || (world != "" && !trainerWorldID.MatchString(world)) {
		if log != nil {
			log.Warn("trainer admission misconfigured; joins will be rejected")
		}
		gate.broken = true
		return gate
	}
	gate.endpoint = endpoint
	return gate
}

func trainerHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func trainerAdmissionEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid trainer service url")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && (u.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return "", errors.New("trainer service url requires TLS or loopback")
	}
	u.Path = strings.TrimRight(u.Path, "/") + trainerAdmissionPath
	u.RawPath = ""
	return u.String(), nil
}

func trainerNormalizeWorld(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func (g *trainerGate) worldFor(serverName string) string {
	if g.world != "" && !g.multi {
		return g.world
	}
	return trainerNormalizeWorld(serverName)
}

func (g *trainerGate) check(ctx context.Context, serverName, xuid string) (joinOutcome, error) {
	if g == nil {
		return joinSucceeded, nil
	}
	if g.broken {
		return joinTrainerFailed, errTrainerUnavailable
	}
	world := g.worldFor(serverName)
	if !trainerWorldID.MatchString(world) || !trainerXUID.MatchString(xuid) {
		return joinTrainerFailed, errTrainerUnavailable
	}
	allow, to, err := g.admit(ctx, world, xuid)
	if err != nil {
		if g.log != nil {
			g.log.Warn("trainer admission check failed")
		}
		return joinTrainerFailed, errTrainerUnavailable
	}
	if allow {
		return joinSucceeded, nil
	}
	if dest := trainerNormalizeWorld(to); dest != "" && trainerWorldID.MatchString(dest) {
		return joinTrainerDenied, errors.New("Your trainer was moved to " + dest + ". Join that world through the server hub.")
	}
	return joinTrainerHeld, errTrainerHeld
}

func (g *trainerGate) admit(ctx context.Context, world, xuid string) (bool, string, error) {
	body, err := json.Marshal(trainerAdmissionRequest{World: world, XUID: xuid})
	if err != nil {
		return false, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.token)
	res, err := g.client.Do(req)
	if err != nil {
		return false, "", err
	}
	defer func() { _ = res.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(res.Body, trainerAdmissionMaxBody+1))
	if err != nil {
		return false, "", err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 || len(payload) > trainerAdmissionMaxBody {
		return false, "", errors.New("trainer admission rejected")
	}
	var decoded trainerAdmissionResponse
	if err := json.Unmarshal(payload, &decoded); err != nil || decoded.Allow == nil {
		return false, "", errors.New("trainer admission malformed")
	}
	if *decoded.Allow && strings.TrimSpace(decoded.To) != "" {
		return false, "", errors.New("trainer admission malformed")
	}
	return *decoded.Allow, decoded.To, nil
}
