package claim

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/go-jose/go-jose/v4/json"
	"github.com/smell-of-curry/gobds/gobds/service"
)

// Service ...
type Service struct {
	*service.Service
}

// NewService ...
func NewService(c service.Config, log *slog.Logger) *Service {
	return &Service{Service: service.NewService(log, c)}
}

// FetchResult contains claim rows plus HTTP revalidation state.
type FetchResult struct {
	Claims       map[string]PlayerClaim
	NotModified  bool
	LastModified string
	ETag         string
}

// Only this content-based protocol attests the complete response, including
// deletions and equal-time writes. A date from a legacy server is informational.
var snapshotTag = regexp.MustCompile(`^W/"claims-v1-[a-f0-9]{64}"$`)

// FetchClaims makes a full read for callers without a published snapshot.
func (s *Service) FetchClaims() (FetchResult, error) {
	return s.fetchClaims("")
}

func (s *Service) fetchClaims(tag string) (FetchResult, error) {
	if !s.Enabled {
		return FetchResult{Claims: map[string]PlayerClaim{}}, nil
	}
	var lastErr error
	for attempt := 0; attempt <= service.MaxRetries; attempt++ {
		if s.Closed {
			return FetchResult{}, fmt.Errorf("service closed")
		}
		if attempt > 0 {
			time.Sleep(service.RetryDelay)
		}

		ctx, cancel := context.WithTimeout(context.Background(), service.RequestTimeout)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
		if err != nil {
			cancel()
			return FetchResult{}, fmt.Errorf("failed to create request: %w", err)
		}
		request.Header.Set("authorization", s.Key)
		if tag != "" {
			request.Header.Set("If-None-Match", tag)
		}

		response, err := s.Client.Do(request)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("request failed: %w", err)
			if service.ErrorIsTemporary(err) {
				continue
			}
			return FetchResult{}, lastErr
		}

		result, err, retry := s.handleFetchResponse(response, cancel, tag)
		if retry {
			lastErr = err
			continue
		}
		if err != nil {
			return FetchResult{}, err
		}
		return result, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("claims service unavailable")
	}
	return FetchResult{}, lastErr
}

// handleFetchResponse closes the body, cancels the request context, and returns
// (result, err, retry). retry=true means the caller should continue the loop.
func (s *Service) handleFetchResponse(response *http.Response, cancel context.CancelFunc, tag string) (FetchResult, error, bool) {
	defer cancel()
	defer func() { _ = response.Body.Close() }()

	switch response.StatusCode {
	case http.StatusOK:
		var claimResponse []ResponseModel
		dec := json.NewDecoder(response.Body)
		if err := dec.Decode(&claimResponse); err != nil {
			return FetchResult{}, fmt.Errorf("failed to decode response: %w", err), true
		}
		if claimResponse == nil || dec.Decode(new(any)) != io.EOF {
			return FetchResult{}, fmt.Errorf("expected one complete claims array"), false
		}
		obj := make(map[string]PlayerClaim, len(claimResponse))
		for _, v := range claimResponse {
			if _, exists := obj[v.Key]; exists {
				return FetchResult{}, fmt.Errorf("duplicate claim response key"), false
			}
			obj[v.Key] = v.Data
		}
		etag := response.Header.Get("ETag")
		if !snapshotTag.MatchString(etag) || len(response.Header.Values("ETag")) != 1 {
			etag = ""
		}
		return FetchResult{
			Claims:       obj,
			LastModified: response.Header.Get("Last-Modified"),
			ETag:         etag,
		}, nil, false
	case http.StatusNotModified:
		if tag == "" || response.Header.Get("ETag") != tag || len(response.Header.Values("ETag")) != 1 {
			return FetchResult{}, fmt.Errorf("claims service returned 304 without a matching validator"), false
		}
		return FetchResult{NotModified: true, ETag: tag}, nil, false
	case http.StatusTooManyRequests:
		return FetchResult{}, fmt.Errorf("rate limited"), true
	default:
		return FetchResult{}, fmt.Errorf("unexpected status code: %d", response.StatusCode), true
	}
}
