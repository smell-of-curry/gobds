package gobds

import (
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/df-mc/go-nethernet"
	"github.com/pion/webrtc/v4"
)

func TestGameCountryAddress(t *testing.T) {
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		want := netip.MustParseAddr(address).Unmap()
		peer := &net.UDPAddr{IP: net.ParseIP(address), Port: 19132}
		if got := gameCountryAddress(peer); got != want {
			t.Errorf("direct %s: got %s, want %s", address, got, want)
		}
	}
	for _, address := range []string{
		"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.0.0.1", "192.0.2.1",
		"192.168.0.1", "198.19.0.1", "224.0.0.1", "240.0.0.1",
		"::1", "2001:db8::1", "3fff::1", "fc00::1", "fe80::1",
	} {
		peer := &net.UDPAddr{IP: net.ParseIP(address), Port: 19132}
		if got := gameCountryAddress(peer); got.IsValid() {
			t.Errorf("private or special-use address %s passed the filter", address)
		}
	}
}

func TestSelectedNetherNetGameCountryAddress(t *testing.T) {
	selected := webrtc.ICECandidate{
		Address: "1.1.1.1", Port: 19132, Protocol: webrtc.ICEProtocolUDP,
	}
	advertised := webrtc.ICECandidate{
		Address: "8.8.8.8", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeSrflx,
	}
	want := netip.MustParseAddr(selected.Address)
	for _, candidateType := range []webrtc.ICECandidateType{
		webrtc.ICECandidateTypeHost, webrtc.ICECandidateTypeSrflx, webrtc.ICECandidateTypePrflx,
	} {
		selected.Typ = candidateType
		peer := &nethernet.Addr{SelectedCandidate: &selected, Candidates: []webrtc.ICECandidate{advertised}}
		if got := gameCountryAddress(peer); got != want {
			t.Errorf("selected %v candidate: got %s, want %s", candidateType, got, want)
		}
	}

	for name, candidate := range map[string]*webrtc.ICECandidate{
		"missing":           nil,
		"relay":             {Address: "1.1.1.1", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeRelay},
		"unknown":           {Address: "1.1.1.1", Port: 19132, Protocol: webrtc.ICEProtocolUDP},
		"TCP":               {Address: "1.1.1.1", Port: 19132, Protocol: webrtc.ICEProtocolTCP, Typ: webrtc.ICECandidateTypeHost},
		"unbound":           {Address: "1.1.1.1", Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeHost},
		"private":           {Address: "192.168.0.1", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeHost},
		"reserved":          {Address: "192.0.2.1", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeSrflx},
		"invalid":           {Address: "peer.local", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeHost},
		"zoned IPv6":        {Address: "2606:4700:4700::1111%eth0", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeHost},
		"zoned mapped IPv4": {Address: "::ffff:1.1.1.1%eth0", Port: 19132, Protocol: webrtc.ICEProtocolUDP, Typ: webrtc.ICECandidateTypeHost},
	} {
		peer := &nethernet.Addr{SelectedCandidate: candidate, Candidates: []webrtc.ICECandidate{advertised}}
		if got := gameCountryAddress(peer); got.IsValid() {
			t.Errorf("%s candidate produced %s", name, got)
		}
	}
}

func TestGameCountryLookupOmitsInvalidCodesAndAddresses(t *testing.T) {
	peer := &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 19132}
	for _, code := range []string{"us", "USA", "ÅZ", "A1", ""} {
		cfg := gameActivityConfig{countryLookup: func(netip.Addr) string { return code }}
		if got := cfg.countryAt(peer); got != "" {
			t.Errorf("invalid code %q reached the telemetry fields", got)
		}
	}
	cfg := gameActivityConfig{countryLookup: func(netip.Addr) string {
		t.Error("attempted a lookup for an excluded address")
		return "US"
	}}
	if got := cfg.countryAt(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 19132}); got != "" {
		t.Errorf("got country %q for an excluded address", got)
	}
}

func TestGameCountryDBTypeAllowsOnlyCountryProducts(t *testing.T) {
	accepted := []string{"GeoLite2-Country", "GeoIP2-Country", "DBIP-Country-Lite"}
	for _, databaseType := range accepted {
		if !isGameCountryDBType(databaseType) {
			t.Errorf("country database %q was rejected", databaseType)
		}
	}
	rejected := []string{"GeoLite2-City", "GeoIP2-City", "DBIP-City-Lite", "DBIP-ASN-Lite", ""}
	for _, databaseType := range rejected {
		if isGameCountryDBType(databaseType) {
			t.Errorf("unexpected database type %q was accepted", databaseType)
		}
	}
}

func TestOpenGameCountryDBLeavesInvalidFilesDisabled(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	invalid := filepath.Join(t.TempDir(), "country.mmdb")
	if err := os.WriteFile(invalid, []byte("invalid mmdb"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "relative.mmdb", invalid, invalid + ".missing"} {
		t.Setenv("GAME_SESSIONS_COUNTRY_DB", path)
		if db := openGameCountryDB(log); db != nil {
			_ = db.Close()
			t.Fatal("expected lookup to stay disabled")
		}
	}
}
