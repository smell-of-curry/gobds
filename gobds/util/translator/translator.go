package translator

import (
	"strings"
	"sync"

	"github.com/sandertv/gophertunnel/minecraft/resource"
)

// MappedTranslations ...
type MappedTranslations map[string]map[string]string

var (
	translations  = make(MappedTranslations)
	translationMu sync.RWMutex
)

// TranslationFor ...
func TranslationFor(lang string) (map[string]string, bool) {
	translationMu.RLock()
	defer translationMu.RUnlock()
	t, ok := translations[lang]
	if !ok {
		return nil, ok
	}
	return t, ok
}

// TranslationForMap looks up a translation in an isolated server map.
func TranslationForMap(mapped MappedTranslations, lang string) (map[string]string, bool) {
	t, ok := mapped[lang]
	return t, ok
}

// SetTranslationFor merges t into the map already stored for lang.
// A key present in both maps keeps the value from t (later pack wins).
func SetTranslationFor(lang string, t map[string]string) {
	translationMu.Lock()
	defer translationMu.Unlock()
	dst := translations[lang]
	if dst == nil {
		dst = make(map[string]string, len(t))
		translations[lang] = dst
	}
	for k, v := range t {
		dst[k] = v
	}
}

// Setup loads every language file in the pack into the shared translation
// map. A pack with no texts/ directory (audio, 3d, and other asset-only
// packs) is skipped. Split texts packs list every language in
// languages.json but ship one .lang each, so missing .lang files are skipped.
func Setup(rp *resource.Pack) error {
	languages, err := SupportedLanguages(rp)
	if err != nil {
		if strings.Contains(err.Error(), "not found in the resource pack") {
			return nil
		}
		return err
	}
	for _, l := range languages {
		mapped, err := TranslationMapFor(rp, l)
		if err != nil {
			if strings.Contains(err.Error(), "not found in the resource pack") {
				continue
			}
			return err
		}
		SetTranslationFor(l, mapped)
	}
	return nil
}

// LoadPacks creates an isolated translation map for one server's pack stack.
// Packs must be passed highest-priority first, matching ResourcePackStack.
// Asset-only packs and split text packs may omit language files, as in Setup.
func LoadPacks(packs []*resource.Pack) (MappedTranslations, error) {
	translations := make(MappedTranslations)
	for i := len(packs) - 1; i >= 0; i-- {
		languages, err := SupportedLanguages(packs[i])
		if err != nil {
			if strings.Contains(err.Error(), "not found in the resource pack") {
				continue
			}
			return nil, err
		}
		for _, language := range languages {
			mapped, err := TranslationMapFor(packs[i], language)
			if err != nil {
				if strings.Contains(err.Error(), "not found in the resource pack") {
					continue
				}
				return nil, err
			}
			dst := translations[language]
			if dst == nil {
				dst = make(map[string]string, len(mapped))
				translations[language] = dst
			}
			for key, value := range mapped {
				dst[key] = value
			}
		}
	}
	return translations, nil
}
