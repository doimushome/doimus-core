package i18n

import (
	"reflect"
	"strings"
	"testing"
)

func TestAllCatalogsComplete(t *testing.T) {
	for code, msg := range catalogs {
		value := reflect.ValueOf(msg).Elem()
		typ := value.Type()
		for i := 0; i < typ.NumField(); i++ {
			if strings.TrimSpace(value.Field(i).String()) == "" {
				t.Errorf("%s: %s is empty", code, typ.Field(i).Name)
			}
		}
	}
}

func TestAllCatalogsMatchEnglishPlaceholders(t *testing.T) {
	en := reflect.ValueOf(For("en")).Elem()
	enType := en.Type()
	for code, msg := range catalogs {
		if code == "en" {
			continue
		}
		value := reflect.ValueOf(msg).Elem()
		for i := 0; i < enType.NumField(); i++ {
			enVerbs := formatVerbs(en.Field(i).String())
			gotVerbs := formatVerbs(value.Field(i).String())
			if gotVerbs != enVerbs {
				t.Errorf("%s.%s placeholders = %q; want %q", code, enType.Field(i).Name, gotVerbs, enVerbs)
			}
		}
	}
}

// formatVerbs extracts the ordered format-verb letters, skipping literal %%.
func formatVerbs(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' || i+1 >= len(s) {
			continue
		}
		if s[i+1] == '%' {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '$') {
			j++
		}
		if j < len(s) {
			b.WriteByte(s[j])
		}
		i = j
	}
	return b.String()
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"it":      "it",
		"it-IT":   "it",
		"DE_at":   "de",
		"zh-Hans": "zh",
		"unknown": "en",
		"":        "en",
		"fr-CA":   "fr",
		"ja-JP":   "ja",
		"RU":      "ru",
		"nl-NL":   "nl",
		"es-ES":   "es",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestItalianCatalog(t *testing.T) {
	it := For("it-IT")
	if it.Scheduled != "Pianificata" {
		t.Errorf("Scheduled = %q", it.Scheduled)
	}
	if it.ActionClosed != "Chiuso: %s" {
		t.Errorf("ActionClosed = %q", it.ActionClosed)
	}
	if it.CatSmokePush != "Fumo" {
		t.Errorf("CatSmokePush = %q", it.CatSmokePush)
	}
}
