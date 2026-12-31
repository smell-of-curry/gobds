package authentication

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-jose/go-jose/v4/json"
	"github.com/smell-of-curry/gobds/gobds/service"
)

// Service ...
type Service struct {
	*service.Service

	// precheck has its own connection pool, so logins waiting on a slow Hub
	// cannot use up the connections AuthenticationOf needs.
	precheck *http.Client
}

// NewService ...
func NewService(log *slog.Logger, c service.Config) *Service {
	return &Service{Service: service.NewService(log, c), precheck: service.NewService(log, c).Client}
}

var (
	// ErrRecordNotFound is returned when there is no current Hub transfer record.
	ErrRecordNotFound = errors.New("no authentication record found")
	// ErrRecordExpired is the ErrRecordNotFound of a transfer that ran out of time.
	ErrRecordExpired = fmt.Errorf("%w: transfer expired", ErrRecordNotFound)
)

// Precheck asks the Hub once, without retries, whether xuid may join. Nil is a
// yes. ErrRecordNotFound and ErrRecordExpired are the Hub's own no, which names
// a reason. A bare 404 from something in front of the Hub is any other error.
func (s *Service) Precheck(xuid string, ctx context.Context) error {
	request, err := s.request(xuid, ctx)
	if err != nil {
		return err
	}
	response, err := s.precheck.Do(request)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()

	var answer struct {
		ResponseModel
		Reason string `json:"reason"`
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&answer); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	switch {
	case response.StatusCode == http.StatusOK && answer.Allowed:
		return nil
	case response.StatusCode == http.StatusNotFound && answer.Reason != "":
		return ErrRecordNotFound
	case response.StatusCode == http.StatusGone && answer.Reason != "":
		return ErrRecordExpired
	default:
		return fmt.Errorf("unexpected answer with status code: %d", response.StatusCode)
	}
}

func (s *Service) request(xuid string, ctx context.Context) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s", s.URL, xuid), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	request.Header.Set("authorization", s.Key)
	return request, nil
}

// AuthenticationOf ...
func (s *Service) AuthenticationOf(xuid string, ctx context.Context) (*ResponseModel, error) {
	if !s.Enabled {
		return &ResponseModel{Allowed: true}, nil
	}
	var lastErr error
	for attempt := 0; attempt <= service.MaxRetries; attempt++ {
		if s.Closed {
			return nil, fmt.Errorf("service closed")
		}
		if attempt > 0 {
			time.Sleep(service.RetryDelay)
		}

		request, err := s.request(xuid, ctx)
		if err != nil {
			return nil, err
		}

		response, err := s.Client.Do(request)
		if err != nil {
			lastErr = fmt.Errorf("request failed: %w", err)
			if service.ErrorIsTemporary(err) {
				continue
			}
			return nil, lastErr
		}

		switch response.StatusCode {
		case http.StatusNotFound, http.StatusGone:
			_ = response.Body.Close()
			return nil, ErrRecordNotFound
		case http.StatusOK:
			var responseModel ResponseModel
			if err = json.NewDecoder(response.Body).Decode(&responseModel); err != nil {
				_ = response.Body.Close()
				return nil, fmt.Errorf("failed to decode response: %w", err)
			}
			_ = response.Body.Close()
			return &responseModel, nil
		case http.StatusTooManyRequests:
			_ = response.Body.Close()
			lastErr = fmt.Errorf("rate limited")
			continue
		default:
			_ = response.Body.Close()
			lastErr = fmt.Errorf("unexpected status code: %d", response.StatusCode)
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("authentication service unavailable")
	}
	return nil, lastErr
}
