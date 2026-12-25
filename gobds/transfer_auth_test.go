package gobds

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/smell-of-curry/gobds/gobds/service"
	"github.com/smell-of-curry/gobds/gobds/service/authentication"
	"github.com/smell-of-curry/gobds/gobds/session"
)

type transferTicketConn struct{ session.Conn }

func (transferTicketConn) IdentityData() login.IdentityData {
	return login.IdentityData{XUID: "12345"}
}

func TestHubTicketOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   joinOutcome
	}{
		{"missing", http.StatusNotFound, joinHubAuthDenied},
		{"expired", http.StatusGone, joinHubAuthDenied},
		{"invalid service reply", http.StatusOK, joinHubAuthFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer hub.Close()
			auth := authentication.NewService(slog.Default(), service.Config{URL: hub.URL, Enabled: true})
			proxy := GoBDS{conf: &Config{AuthenticationService: auth}}
			outcome, err := proxy.admit(transferTicketConn{}, &Server{}, context.Background())
			if outcome != tc.want || err == nil || !strings.Contains(err.Error(), "server hub") || strings.Contains(err.Error(), "12345") {
				t.Fatalf("expected safe Hub response with outcome %v, got %v and %v", tc.want, outcome, err)
			}
		})
	}
}
