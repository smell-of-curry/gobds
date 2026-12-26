package gobds

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/smell-of-curry/gobds/gobds/session"
)

type trainerTicketConn struct{ session.Conn }

func (trainerTicketConn) IdentityData() login.IdentityData {
	return login.IdentityData{XUID: "12345", DisplayName: "Trainer"}
}

func trainerTestGate(t *testing.T, handler http.HandlerFunc) *trainerGate {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	endpoint, err := trainerAdmissionEndpoint(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &trainerGate{
		endpoint: endpoint,
		token:    "proxy-secret",
		client:   trainerHTTPClient(time.Second),
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestTrainerAdmissionOffByDefault(t *testing.T) {
	t.Setenv("TRAINER_SERVICE_URL", "")
	t.Setenv("TRAINER_PROXY_TOKEN", "")
	t.Setenv("TRAINER_WORLD", "")
	if trainerAdmissionFromEnv(slog.Default(), false) != nil {
		t.Fatal("unset trainer env must leave the gate off")
	}
	proxy := GoBDS{conf: &Config{}}
	outcome, err := proxy.admit(trainerTicketConn{}, &Server{Name: "GOLD"}, context.Background())
	if err != nil || outcome != joinSucceeded {
		t.Fatalf("unconfigured admit = %v %v", outcome, err)
	}
}

func TestTrainerAdmissionHTTPAllowAndDeny(t *testing.T) {
	var got trainerAdmissionRequest
	var auth, path, method, contentType string
	gate := trainerTestGate(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, auth, contentType = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
	})
	gate.world = "gold"
	outcome, err := gate.check(context.Background(), "SILVER", "12345")
	if err != nil || outcome != joinSucceeded {
		t.Fatalf("allow = %v %v", outcome, err)
	}
	if method != http.MethodPost || path != trainerAdmissionPath || auth != "Bearer proxy-secret" || contentType != "application/json" {
		t.Fatalf("request = %s %s %s %s", method, path, auth, contentType)
	}
	if got.World != "gold" || got.XUID != "12345" {
		t.Fatalf("payload = %+v", got)
	}

	gate = trainerTestGate(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "to": "Silver"})
	})
	outcome, err = gate.check(context.Background(), "GOLD", "12345")
	if outcome != joinTrainerDenied || err == nil || !strings.Contains(err.Error(), "silver") || strings.Contains(err.Error(), "12345") {
		t.Fatalf("moved = %v %v", outcome, err)
	}

	gate = trainerTestGate(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": false})
	})
	outcome, err = gate.check(context.Background(), "GOLD", "12345")
	if outcome != joinTrainerHeld || err == nil || !strings.Contains(err.Error(), "temporarily held") || strings.Contains(err.Error(), "12345") {
		t.Fatalf("held = %v %v", outcome, err)
	}
}

func TestTrainerAdmissionFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"status", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }},
		{"malformed", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"allow":"yes"}`)) }},
		{"missing allow", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }},
		{"allow with destination", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"allow":true,"to":"silver"}`))
		}},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1/elsewhere", http.StatusFound)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := trainerTestGate(t, tc.handler)
			outcome, err := gate.check(context.Background(), "gold", "12345")
			if outcome != joinTrainerFailed || err == nil || err.Error() != errTrainerUnavailable.Error() || strings.Contains(err.Error(), "12345") {
				t.Fatalf("fail closed = %v %v", outcome, err)
			}
		})
	}

	t.Run("timeout", func(t *testing.T) {
		gate := trainerTestGate(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
		})
		gate.client = trainerHTTPClient(20 * time.Millisecond)
		outcome, err := gate.check(context.Background(), "gold", "12345")
		if outcome != joinTrainerFailed || err == nil {
			t.Fatalf("timeout = %v %v", outcome, err)
		}
	})
}

func TestTrainerAdmissionEnvAndWorlds(t *testing.T) {
	t.Setenv("TRAINER_SERVICE_URL", "https://api.example.test")
	t.Setenv("TRAINER_PROXY_TOKEN", "")
	t.Setenv("TRAINER_WORLD", "gold")
	broken := trainerAdmissionFromEnv(slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if broken == nil || !broken.broken {
		t.Fatal("partial trainer env must fail closed")
	}
	outcome, err := broken.check(context.Background(), "gold", "12345")
	if outcome != joinTrainerFailed || err == nil {
		t.Fatalf("broken gate = %v %v", outcome, err)
	}

	if _, err := trainerAdmissionEndpoint("http://example.com"); err == nil {
		t.Fatal("cleartext remote trainer URL accepted")
	}
	if _, err := trainerAdmissionEndpoint("https://user:secret@api.example.test"); err == nil {
		t.Fatal("trainer URL credentials accepted")
	}

	single := &trainerGate{world: "gold"}
	if single.worldFor("SILVER") != "gold" {
		t.Fatal("single-target gate must use TRAINER_WORLD")
	}
	multi := &trainerGate{world: "gold", multi: true}
	if multi.worldFor("SILVER") != "silver" {
		t.Fatal("multi-target gate must derive world from the actual target")
	}

	gate := trainerTestGate(t, func(w http.ResponseWriter, r *http.Request) {
		var req trainerAdmissionRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.World != "silver" {
			t.Errorf("world = %q", req.World)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
	})
	gate.multi = true
	gate.world = "gold"
	if outcome, err := gate.check(context.Background(), "SILVER", "12345"); err != nil || outcome != joinSucceeded {
		t.Fatalf("derived world admit = %v %v", outcome, err)
	}
}

func TestTrainerAdmissionProtectsAdmitPath(t *testing.T) {
	gate := trainerTestGate(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "to": "silver"})
	})
	proxy := GoBDS{conf: &Config{}, trainer: gate}
	outcome, err := proxy.admit(trainerTicketConn{}, &Server{Name: "GOLD"}, context.Background())
	if outcome != joinTrainerDenied || err == nil || !strings.Contains(err.Error(), "silver") {
		t.Fatalf("admit gate = %v %v", outcome, err)
	}
}
