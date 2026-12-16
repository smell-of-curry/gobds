package session

import (
	"testing"

	"github.com/smell-of-curry/gobds/gobds/util/translator"
)

func TestTranslationForUsesIsolatedServerMap(t *testing.T) {
	const lang = "zz_SESSION_ISOLATION"
	translator.SetTranslationFor(lang, map[string]string{"item.test": "global"})

	s := &Session{translations: translator.MappedTranslations{
		lang: {"item.test": "world-a"},
	}}
	got, ok := s.TranslationFor(lang)
	if !ok || got["item.test"] != "world-a" {
		t.Fatalf("isolated translation = %#v, %v", got, ok)
	}
	if got, ok = (&Session{}).TranslationFor(lang); !ok || got["item.test"] != "global" {
		t.Fatalf("legacy translation = %#v, %v", got, ok)
	}
}
