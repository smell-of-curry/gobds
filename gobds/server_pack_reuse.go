package gobds

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"

	"github.com/sandertv/gophertunnel/minecraft/resource"
	"github.com/smell-of-curry/gobds/gobds/util/translator"
)

// A memo exists only during one Config build. Keep at most the last complete
// local archive stack. As for the two listeners on a single world, the pack
// objects are immutable after loading. Mutable per-world state stays separate.
type serverPackReuse struct {
	specs     []PackConfig
	offers    []packOffer
	languages translator.MappedTranslations
}

func cloneTranslations(src translator.MappedTranslations) translator.MappedTranslations {
	dst := make(translator.MappedTranslations, len(src))
	for language, table := range src {
		dst[language] = maps.Clone(table)
	}
	return dst
}

func (r *serverPackReuse) load(c UserConfig, s ServerConfig, log *slog.Logger) ([]packOffer, translator.MappedTranslations, error) {
	if s.UseServerPacks && len(r.offers) > 0 && slices.Equal(r.specs, s.Packs) {
		for i, spec := range s.Packs {
			if err := verifySamePack(spec.Path, r.offers[i].pack); err != nil {
				return nil, nil, fmt.Errorf("recheck server pack %d: %w", i, err)
			}
		}
		log.Info("reused server-specific resource packs", "count", len(r.offers))
		return slices.Clone(r.offers), cloneTranslations(r.languages), nil
	}
	offers, tables, err := c.serverPacks(s, log)
	if err != nil {
		return nil, nil, err
	}
	*r = serverPackReuse{}
	// Keep directory-based packs on the original compile-per-world path.
	for _, spec := range s.Packs {
		st, err := os.Stat(spec.Path)
		if err != nil || !st.Mode().IsRegular() {
			return offers, tables, nil
		}
	}
	*r = serverPackReuse{specs: slices.Clone(s.Packs), offers: slices.Clone(offers), languages: cloneTranslations(tables)}
	return offers, tables, nil
}

// Matching paths alone cannot establish identical contents. Check the actual
// bytes, even for replacements with the same size and timestamp.
func verifySamePack(path string, pack *resource.Pack) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != int64(pack.Len()) {
		return fmt.Errorf("archive type or size changed during configuration")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, io.LimitReader(f, st.Size()+1))
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	expected := pack.Checksum()
	if n != st.Size() || !bytes.Equal(h.Sum(nil), expected[:]) {
		return fmt.Errorf("archive contents changed during configuration")
	}
	return nil
}
