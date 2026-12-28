package gobds

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/df-mc/go-nethernet/endpoint"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
)

func archiveFixture(t *testing.T, key int) []byte {
	t.Helper()
	var raw bytes.Buffer
	z := zip.NewWriter(&raw)
	manifest := fmt.Sprintf(`{"format_version":2,"header":{"name":"test","description":"fixture","uuid":"363dc189-8d9e-4fdb-b4e1-%012d","version":[1,0,0],"min_engine_version":[1,21,0]},"modules":[{"type":"resources","uuid":"388de949-18e5-4228-a447-%012d","version":[1,0,0]}]}`, key, key)
	add := func(path string, data []byte) {
		w, err := z.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	add("manifest.json", []byte(manifest))
	add("texts/languages.json", []byte(`["en_US"]`))
	add("texts/en_US.lang", []byte(fmt.Sprintf("probe=layer%d\n", key)))
	add("assets.bin", bytes.Repeat([]byte{byte(50 + key)}, (1<<20)+137))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func TestImmutablePacksConcurrentTransfers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	dir := t.TempDir()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	var c UserConfig
	c.Resources.PacksRequired = true
	var memo serverPackReuse
	specs := ServerConfig{UseServerPacks: true}
	var data [2][]byte
	for i := range data {
		data[i] = archiveFixture(t, i+1)
		p := filepath.Join(dir, fmt.Sprintf("%d.mcpack", i))
		if err := os.WriteFile(p, data[i], 0600); err != nil {
			t.Fatal(err)
		}
		specs.Packs = append(specs.Packs, PackConfig{Path: p})
	}
	specs.Packs[0].MinMemoryTier = 3
	specs.Packs[0].Language = "en_US"
	a, first, e := memo.load(c, specs, quiet)
	if e != nil {
		t.Fatal(e)
	}
	if first["en_US"]["probe"] != "layer1" {
		t.Fatal("pack priority changed")
	}
	first["en_US"]["probe"] = "changed"
	b, second, e := memo.load(c, specs, quiet)
	if e != nil {
		t.Fatal(e)
	}
	if second["en_US"]["probe"] != "layer1" || a[0].pack != b[0].pack {
		t.Fatal("pack priority or sharing changed")
	}

	var wg sync.WaitGroup
	barrier := make(chan struct{})
	for i, stack := range [][]packOffer{a, b} {
		for _, transport := range []joinTransport{joinRakNet, joinNetherNet} {
			srv := &Server{Name: fmt.Sprintf("FIXTURE%d", i), LocalAddress: "127.0.0.1:0", Log: quiet}
			cfg := c.listenConfig(srv, stack, transport)
			if !cfg.TexturePacksRequired {
				t.Fatal("required offer lost")
			}
			cfg.AuthenticationDisabled = true
			var l Listener
			var dial func(minecraft.Dialer) (*minecraft.Conn, error)
			if transport == joinRakNet {
				ln, e := cfg.Listen("raknet", "127.0.0.1:0")
				if e != nil {
					t.Fatal(e)
				}
				l = listener{ln}
				dial = func(d minecraft.Dialer) (*minecraft.Conn, error) {
					return d.DialContext(ctx, "raknet", ln.Addr().String())
				}
			} else {
				ln, e := c.netherNetListener(srv, cfg, NetherNetConfig{PublicIP: "127.0.0.1"}, netherNetListenOpts{udpIP: net.ParseIP("127.0.0.1"), allowAnonymous: true, keyPath: t.TempDir() + "/fixture.pem"})
				if e != nil {
					t.Fatal(e)
				}
				l = ln
				api := loopbackNetherNetAPI(t)
				url := "http://" + ln.(netherNetListener).endpoint.tcp.Addr().String()
				dial = func(d minecraft.Dialer) (*minecraft.Conn, error) {
					return d.DialContextNetwork(ctx, minecraft.NetherNet{Signaling: endpoint.NewClient(), Dialer: nethernet.Dialer{API: api, DisableTrickleICE: true, Log: quiet}, Log: quiet}, url)
				}
			}
			defer l.Close()
			wg.Go(func() {
				conn, err := l.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.StartGameContext(ctx, minecraft.GameData{EntityRuntimeID: 1, EntityUniqueID: -1}); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-ctx.Done():
				case <-conn.(interface{ Context() context.Context }).Context().Done():
				}
			})
			wg.Go(func() {
				<-barrier
				lang, tier, firstPack := "en_US", 4, 0
				if i == 1 && transport == joinRakNet {
					tier = 1
					firstPack = 1
				}
				if i == 1 && transport == joinNetherNet {
					lang = "de_DE"
					firstPack = 1
				}
				conn, err := dial(minecraft.Dialer{ErrorLog: quiet, IdentityData: login.IdentityData{DisplayName: "TestPeer"}, ClientData: login.ClientData{LanguageCode: lang, MemoryTier: tier}})
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := conn.DoSpawnContext(ctx); err != nil {
					t.Error(err)
					return
				}
				got := conn.ResourcePacks()
				if len(got) != 2-firstPack {
					t.Errorf("world %d offered %d packs", i, len(got))
					return
				}
				checks := make(map[[32]byte]bool)
				for _, pack := range got {
					checks[pack.Checksum()] = true
					if pack.DownloadURL() != "" {
						t.Error("unexpected external delivery")
					}
				}
				for _, body := range data[firstPack:] {
					if !checks[sha256.Sum256(body)] {
						t.Error("client received wrong bytes")
					}
				}
			})
		}
	}
	// A third caller must be free to edit its offer list and language
	// dictionaries while the two other worlds are serving the shared bytes.
	third, more, err := memo.load(c, specs, quiet)
	if err != nil {
		t.Fatal(err)
	}
	more["en_US"]["probe"] = "third"
	_, fourth, err := memo.load(c, specs, quiet)
	if err != nil || fourth["en_US"]["probe"] != "layer1" {
		t.Fatal("reuse mutated cached translations")
	}
	wg.Go(func() {
		<-barrier
		for i := range 64 {
			third[0].filter.MinMemoryTier = i % 5
			third[0].id = fmt.Sprint(i)
			more["en_US"]["probe"] = fmt.Sprint(i)
			_ = third[0].pack.WithContentKey("fixture")
		}
	})
	close(barrier)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("paired transfer timeout")
	}
	if first["en_US"]["probe"] != "changed" || second["en_US"]["probe"] != "layer1" || a[0].id != b[0].id || a[0].pack.Encrypted() {
		t.Fatal("cross-world mutation")
	}
}

func TestImmutablePacksAcrossReload(t *testing.T) {
	d := t.TempDir()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(d, "world.mcpack")
	var c UserConfig
	c.Resources.CommandPath = filepath.Join(d, "commands.json")
	if err := os.WriteFile(c.Resources.CommandPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"A", "B"} {
		c.Network.Servers = append(c.Network.Servers, ServerConfig{Name: name, UseServerPacks: true, Packs: []PackConfig{{Path: path}}})
	}
	create := func(i int) Config {
		if err := os.WriteFile(path, archiveFixture(t, i), 0600); err != nil {
			t.Fatal(err)
		}
		conf, err := c.Config(quiet)
		if err != nil {
			t.Fatal(err)
		}
		return conf
	}
	first, second := create(1), create(2)
	first.Servers[0].Translations["en_US"]["probe"] = "changed"
	if first.Servers[1].Translations["en_US"]["probe"] != "layer1" || second.Servers[0].Translations["en_US"]["probe"] != "layer2" || second.Servers[1].Translations["en_US"]["probe"] != "layer2" {
		t.Fatal("reload used stale or cross-world translation data")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Config(quiet); err == nil {
		t.Fatal("missing local archive accepted")
	}
}
