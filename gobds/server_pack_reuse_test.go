package gobds

import (
	"archive/zip"
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestServerPackReuse(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.mcpack"), filepath.Join(dir, "b.mcpack")
	for _, n := range []string{a, b} {
		if err := os.WriteFile(n, minimalPackZip(t), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var c UserConfig
	var memo serverPackReuse
	original := ServerConfig{UseServerPacks: true, Packs: []PackConfig{{Path: a}, {Path: b, MinMemoryTier: 2, Language: "de_DE"}}}
	load := func(s ServerConfig) ([]packOffer, map[string]map[string]string) {
		p, lang, err := memo.load(c, s, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		return p, lang
	}
	x, lang := load(original)
	lang["probe"] = map[string]string{"text": "first"}
	x[0].id = "local-only"
	y, other := load(original)
	if x[0].pack != y[0].pack || x[1].pack != y[1].pack || x[1].filter != y[1].filter {
		t.Fatal("identical stack not reused")
	}
	if y[0].id == "local-only" || other["probe"] != nil {
		t.Fatal("cached mutable state")
	}
	y[0].id = "changed"
	other["new"] = nil
	if _, leaked := lang["new"]; leaked || x[0].id == "changed" || lang["probe"]["text"] != "first" {
		t.Fatal("mutable state shared")
	}
	for _, mut := range []func([]PackConfig){
		func(p []PackConfig) { p[1].Language = "fr_FR" },
		func(p []PackConfig) { p[1].MinMemoryTier = 3 },
		func(p []PackConfig) { p[1].Path = a },
		func(p []PackConfig) { slices.Reverse(p) },
	} {
		s := original
		s.Packs = slices.Clone(s.Packs)
		mut(s.Packs)
		prev, _ := load(original)
		next, _ := load(s)
		if prev[0].pack == next[0].pack {
			t.Fatal("different stacks shared")
		}
	}
	_, _ = load(original)
	for _, bad := range []ServerConfig{
		{Packs: original.Packs},
		{UseServerPacks: true},
		{UseServerPacks: true, Packs: []PackConfig{{Path: filepath.Join(dir, "absent.mcpack")}}},
		{UseServerPacks: true, Packs: []PackConfig{{Path: a, MinMemoryTier: 5}}},
		{UseServerPacks: true, Packs: []PackConfig{{URL: "https://example.invalid"}}},
	} {
		if _, _, err := memo.load(c, bad, slog.Default()); err == nil {
			t.Fatal("bad stack accepted")
		}
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if _, _, err := new(serverPackReuse).load(c, original, slog.Default()); err == nil {
		t.Fatal("reload used old cache")
	}
}

func TestServerPackReuseChangedSource(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "test.mcpack")
	data := minimalPackZip(t)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var c UserConfig
	original := ServerConfig{UseServerPacks: true, Packs: []PackConfig{{Path: path}}}
	var memo serverPackReuse
	start, _, err := memo.load(c, original, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	// Explicitly preserve size and timestamps to catch metadata-only comparisons.
	data[0] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, first.ModTime(), first.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := memo.load(c, original, slog.Default()); err == nil {
		t.Fatal("reused changed bytes")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := memo.load(c, original, slog.Default()); err == nil {
		t.Fatal("reused missing file")
	}
	if err := os.WriteFile(path, minimalPackZip(t), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := new(serverPackReuse).load(c, original, slog.Default())
	if err != nil || start[0].pack == fresh[0].pack {
		t.Fatal("reused across reload")
	}
}

// Directory packs are compiled on each load, even with identical paths.
func TestServerPackReuseDirectory(t *testing.T) {
	dir := t.TempDir()
	data := minimalPackZip(t)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := z.Open("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	manifest, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	var c UserConfig
	var memo serverPackReuse
	archive := filepath.Join(t.TempDir(), "archive.mcpack")
	if err := os.WriteFile(archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	one := ServerConfig{UseServerPacks: true, Packs: []PackConfig{{Path: archive}}}
	cached, _, err := memo.load(c, one, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	s := ServerConfig{UseServerPacks: true, Packs: []PackConfig{{Path: archive}, {Path: dir}}}
	a, _, err := memo.load(c, s, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := memo.load(c, s, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	fresh, _, err := memo.load(c, one, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if a[0].pack == b[0].pack || a[1].pack == b[1].pack || cached[0].pack == fresh[0].pack {
		t.Fatal("shared a compiled directory")
	}
}
