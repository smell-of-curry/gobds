package gobds

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/restartfu/gophig"
	"github.com/restartfu/gophig/codecs"
	"github.com/smell-of-curry/gobds/gobds/claim"
	"github.com/smell-of-curry/gobds/gobds/session"
)

func TestClaimHardeningDefaultsOff(t *testing.T) {
	config := DefaultConfig()
	if config.Claims.PrefilterEnabled || config.Claims.DenyRenderingEnabled {
		t.Fatal("claim prefilter and deny rendering must default off")
	}
}

func TestReadConfigPingIndicator(t *testing.T) {
	const base = `
[[Network.Servers]]
Name = 'fixture'
LocalAddress = '127.0.0.1:19132'
RemoteAddress = '127.0.0.1:19133'
[Resources]
CommandPath = 'commands.json'
`
	for _, tc := range []struct {
		name, settings string
		wantDisabled   bool
	}{
		{name: "omitted"},
		{name: "empty section", settings: "\n[PingIndicator]\n"},
		{name: "enabled", settings: "\n[PingIndicator]\nEnabled = true\n"},
		{name: "disabled", settings: "\n[PingIndicator]\nEnabled = false\nIdentifier = '&_playerPing:'\n", wantDisabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("config.toml", []byte(base+tc.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("commands.json", []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := ReadConfig()
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := config.Config(slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			if runtime.DisablePingIndicator != tc.wantDisabled {
				t.Fatalf("DisablePingIndicator = %v, want %v", runtime.DisablePingIndicator, tc.wantDisabled)
			}
		})
	}
	t.Run("generated defaults", func(t *testing.T) {
		t.Chdir(t.TempDir())
		config, err := ReadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if config.PingIndicator.Enabled == nil || !*config.PingIndicator.Enabled {
			t.Fatal("generated TOML must enable the ping indicator")
		}
	})
}

func TestClaimDurationsDefaultDuringConfigConversion(t *testing.T) {
	config := UserConfig{}
	config.Network.Servers = []ServerConfig{{
		Name:          "test",
		LocalAddress:  "127.0.0.1:19132",
		RemoteAddress: "127.0.0.1:19133",
	}}
	config.Resources.CommandPath = filepath.Join(t.TempDir(), "commands.json")
	if err := os.WriteFile(config.Resources.CommandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime, err := config.Config(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.ClaimPollInterval != claim.DefaultPollInterval ||
		runtime.ClaimMaxSnapshotAge != claim.DefaultMaxSnapshotAge {
		t.Fatalf(
			"unexpected defaults: poll=%s maxAge=%s",
			runtime.ClaimPollInterval,
			runtime.ClaimMaxSnapshotAge,
		)
	}
	if runtime.Servers[0].ClaimFactory.PollInterval() != claim.DefaultPollInterval {
		t.Fatal("factory did not receive default poll interval")
	}
	defaultTraffic := session.DefaultTrafficConfig()
	if runtime.TrafficProtection.Enforce ||
		runtime.TrafficProtection.Chat != defaultTraffic.Chat ||
		runtime.TrafficProtection.MaxInventoryActions != defaultTraffic.MaxInventoryActions {
		t.Fatalf("missing traffic section did not receive defaults: %+v", runtime.TrafficProtection)
	}
}

func TestNetherNetConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const raw = `
[Network]
[[Network.Servers]]
Name = 'nether'
LocalAddress = '127.0.0.1:19132'
RemoteAddress = '127.0.0.1:19133'
Transport = 'nethernet'
[Network.Servers.NetherNet]
Enabled = true
UDPPort = 19140
PublicIP = '1.2.3.4'
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	g := gophig.NewGophig[UserConfig](path, codecs.TOMLMarshaler{}, os.ModePerm)
	c, err := g.LoadConf()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Network.Servers) != 1 {
		t.Fatalf("servers = %d, want 1", len(c.Network.Servers))
	}
	s := c.Network.Servers[0]
	if s.Transport != "nethernet" || !s.NetherNet.Enabled || s.NetherNet.UDPPort != 19140 || s.NetherNet.PublicIP != "1.2.3.4" {
		t.Fatalf("parsed %#v", s)
	}
	if err = g.SaveConf(c); err != nil {
		t.Fatal(err)
	}
	c2, err := g.LoadConf()
	if err != nil {
		t.Fatal(err)
	}
	s2 := c2.Network.Servers[0]
	if s2.Transport != s.Transport || s2.NetherNet != s.NetherNet {
		t.Fatalf("round-trip %#v vs %#v", s2, s)
	}

	c.Resources.CommandPath = filepath.Join(t.TempDir(), "commands.json")
	if err = os.WriteFile(c.Resources.CommandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime, err := c.Config(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(runtime.Servers[0].ListenerFuncs); got != 2 {
		t.Fatalf("ListenerFuncs = %d, want 2", got)
	}
}

func TestInvalidTransportRejected(t *testing.T) {
	config := UserConfig{}
	config.Network.Servers = []ServerConfig{{
		Name:          "test",
		LocalAddress:  "127.0.0.1:19132",
		RemoteAddress: "127.0.0.1:19133",
		Transport:     "webrtc",
	}}
	config.Resources.CommandPath = filepath.Join(t.TempDir(), "commands.json")
	if err := os.WriteFile(config.Resources.CommandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Config(slog.Default()); err == nil {
		t.Fatal("expected invalid transport error")
	}
}

func TestPackConfigTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const raw = `
[Resources]
URLResources = ['https://example.invalid/legacy.mcpack']
PathResources = ['packs/old.mcpack']

[[Resources.Packs]]
URL = 'https://example.invalid/texts-en_US.mcpack'
Path = ''
MinMemoryTier = 0
Language = ''

[[Resources.Packs]]
URL = ''
Path = 'packs/3d.mcpack'
MinMemoryTier = 2
Language = 'de_DE'

[[Network.Servers]]
Name = 'world-a'
LocalAddress = '127.0.0.1:19132'
RemoteAddress = '127.0.0.1:19133'
UseServerPacks = true
[[Network.Servers.Packs]]
Path = 'packs/world-a.mcpack'
MinMemoryTier = 0
Language = ''
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	g := gophig.NewGophig[UserConfig](path, codecs.TOMLMarshaler{}, os.ModePerm)
	c, err := g.LoadConf()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Resources.URLResources) != 1 || c.Resources.URLResources[0] != "https://example.invalid/legacy.mcpack" {
		t.Fatalf("URLResources = %#v", c.Resources.URLResources)
	}
	if len(c.Resources.PathResources) != 1 || c.Resources.PathResources[0] != "packs/old.mcpack" {
		t.Fatalf("PathResources = %#v", c.Resources.PathResources)
	}
	if len(c.Resources.Packs) != 2 {
		t.Fatalf("Packs = %d, want 2", len(c.Resources.Packs))
	}
	first, second := c.Resources.Packs[0], c.Resources.Packs[1]
	if first.URL == "" || first.Path != "" || first.MinMemoryTier != 0 || first.Language != "" {
		t.Fatalf("first pack = %+v", first)
	}
	if second.URL != "" || second.Path != "packs/3d.mcpack" || second.MinMemoryTier != 2 || second.Language != "de_DE" {
		t.Fatalf("second pack = %+v", second)
	}
	if len(c.Network.Servers) != 1 || !c.Network.Servers[0].UseServerPacks || len(c.Network.Servers[0].Packs) != 1 {
		t.Fatalf("server-specific packs were not parsed: %+v", c.Network.Servers)
	}
	if c.Network.Servers[0].Packs[0].Path != "packs/world-a.mcpack" {
		t.Fatalf("server pack = %+v", c.Network.Servers[0].Packs[0])
	}
}

func TestServerPackStackFailsClosed(t *testing.T) {
	commandPath := filepath.Join(t.TempDir(), "commands.json")
	if err := os.WriteFile(commandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := func() UserConfig {
		c := UserConfig{}
		c.Network.Servers = []ServerConfig{{
			Name:           "world-a",
			LocalAddress:   "127.0.0.1:19132",
			RemoteAddress:  "127.0.0.1:19133",
			UseServerPacks: true,
		}}
		c.Resources.CommandPath = commandPath
		return c
	}
	if _, err := base().Config(slog.Default()); err == nil {
		t.Fatal("expected missing server pack list to fail")
	}

	c := base()
	c.Network.Servers[0].Packs = []PackConfig{{Path: filepath.Join(t.TempDir(), "missing.mcpack")}}
	if _, err := c.Config(slog.Default()); err == nil {
		t.Fatal("expected incomplete server pack stack to fail")
	}

	c = base()
	c.Network.Servers[0].Packs = []PackConfig{{URL: "https://example.invalid/world.mcpack"}}
	if _, err := c.Config(slog.Default()); err == nil {
		t.Fatal("expected non-local server pack to fail")
	}
}

func TestServerPacksUsePairedRakNetAndNetherNetListeners(t *testing.T) {
	tmp := t.TempDir()
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(workingDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
	packPath := filepath.Join(tmp, "world.mcpack")
	if err := os.WriteFile(packPath, minimalPackZip(t), 0o600); err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpPort := udp.LocalAddr().(*net.UDPAddr).Port
	_ = udp.Close()

	c := UserConfig{}
	c.Network.Servers = []ServerConfig{{
		Name:           "world-a",
		LocalAddress:   "127.0.0.1:0",
		RemoteAddress:  "127.0.0.1:19133",
		UseServerPacks: true,
		Packs:          []PackConfig{{Path: packPath}},
		NetherNet:      NetherNetConfig{Enabled: true, UDPPort: udpPort},
	}}
	c.Resources.CommandPath = filepath.Join(tmp, "commands.json")
	if err := os.WriteFile(c.Resources.CommandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime, err := c.Config(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	srv := runtime.Servers[0]
	if len(srv.ListenerFuncs) != 2 {
		t.Fatalf("listener funcs = %d, want RakNet and NetherNet", len(srv.ListenerFuncs))
	}
	if srv.Translations == nil {
		t.Fatal("isolated translation map must be non-nil, even for asset-only packs")
	}
	// Both actual listener factories must bind successfully from the same
	// server config and close cleanly; this exercises paired transport setup.
	listeners := make([]Listener, 0, len(srv.ListenerFuncs))
	for _, makeListener := range srv.ListenerFuncs {
		l, err := makeListener()
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			t.Fatal(err)
		}
		listeners = append(listeners, l)
	}
	for _, l := range listeners {
		if err := l.Close(); err != nil {
			t.Errorf("close listener: %v", err)
		}
	}
}

func TestNetherNetEnabledRequiresUDPPort(t *testing.T) {
	config := UserConfig{}
	config.Network.Servers = []ServerConfig{{
		Name:          "test",
		LocalAddress:  "127.0.0.1:19132",
		RemoteAddress: "127.0.0.1:19133",
		NetherNet:     NetherNetConfig{Enabled: true, UDPPort: 0},
	}}
	config.Resources.CommandPath = filepath.Join(t.TempDir(), "commands.json")
	if err := os.WriteFile(config.Resources.CommandPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Config(slog.Default()); err == nil {
		t.Fatal("expected UDPPort required error")
	}
}
