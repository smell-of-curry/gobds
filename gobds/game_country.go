package gobds

import (
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/df-mc/go-nethernet"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
	"github.com/pion/webrtc/v4"
)

var gameCountryCode = regexp.MustCompile(`^[A-Z]{2}$`)

var assignedIPv6CountrySpace = netip.MustParsePrefix("2000::/3")

// Reject special-purpose ranges that netip considers unicast but whose
// addresses would not identify a direct, publicly routed client.
var excludedCountryNetworks = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func openGameCountryDB(log *slog.Logger) *maxminddb.Reader {
	path := strings.TrimSpace(os.Getenv("GAME_SESSIONS_COUNTRY_DB"))
	if path == "" {
		return nil
	}
	if !filepath.IsAbs(path) {
		log.Warn("game country telemetry disabled: expected an absolute MMDB path")
		return nil
	}
	// Check the provisioned file before opening it. FIFOs and devices are
	// inappropriate here, including when reached through a symlink.
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		log.Warn("game country telemetry disabled: country database unavailable")
		return nil
	}
	db, err := maxminddb.Open(path)
	if err != nil {
		log.Warn("game country telemetry disabled: could not open country database")
		return nil
	}
	if !isGameCountryDBType(db.Metadata.DatabaseType) || db.Verify() != nil {
		_ = db.Close()
		log.Warn("game country telemetry disabled: expected a valid Country MMDB")
		return nil
	}
	return db
}

func isGameCountryDBType(databaseType string) bool {
	switch databaseType {
	case "GeoLite2-Country", "GeoIP2-Country", "DBIP-Country-Lite":
		return true
	default:
		return false
	}
}

func lookupGameCountry(db *maxminddb.Reader, ip netip.Addr) string {
	var country string
	if err := db.Lookup(ip).DecodePath(&country, "country", "iso_code"); err != nil {
		return ""
	}
	return country
}

func gameCountryAddress(remote net.Addr) netip.Addr {
	var ip netip.Addr
	switch peer := remote.(type) {
	case *net.UDPAddr:
		if peer == nil || peer.Zone != "" || peer.Port <= 0 || peer.Port > 65535 {
			return netip.Addr{}
		}
		ip = peer.AddrPort().Addr()
	case *nethernet.Addr:
		if peer == nil {
			return netip.Addr{}
		}
		ip = selectedNetherNetCountryAddress(peer.SelectedCandidate)
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !assignedIPv6CountrySpace.Contains(ip)) {
		return netip.Addr{}
	}
	for _, excluded := range excludedCountryNetworks {
		if excluded.Contains(ip) {
			return netip.Addr{}
		}
	}
	return ip
}

// Only the nominated remote candidate describes the established connection.
// Signaled-only candidates and remote TURN relays provide no country observation.
func selectedNetherNetCountryAddress(candidate *webrtc.ICECandidate) netip.Addr {
	if candidate == nil || candidate.Protocol != webrtc.ICEProtocolUDP || candidate.Port == 0 {
		return netip.Addr{}
	}
	switch candidate.Typ {
	case webrtc.ICECandidateTypeHost, webrtc.ICECandidateTypeSrflx, webrtc.ICECandidateTypePrflx:
		ip, _ := netip.ParseAddr(candidate.Address)
		if ip.Zone() != "" {
			return netip.Addr{}
		}
		return ip
	default:
		return netip.Addr{}
	}
}

func (c *gameActivityConfig) countryAt(remote net.Addr) string {
	if c.countryLookup == nil {
		return ""
	}
	ip := gameCountryAddress(remote)
	if !ip.IsValid() {
		return ""
	}
	country := c.countryLookup(ip)
	if !gameCountryCode.MatchString(country) {
		return ""
	}
	return country
}
