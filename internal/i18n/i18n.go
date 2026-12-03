// Package i18n holds every user-facing dashboard string (and the provider
// setup guides, also used by the CLI) in English and Arabic.
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

//go:embed *.json
var files embed.FS

var (
	once   sync.Once
	tables map[string]map[string]string
)

func load() {
	tables = map[string]map[string]string{}
	for _, lang := range Languages {
		b, err := files.ReadFile(lang + ".json")
		if err != nil {
			panic(err)
		}
		m := map[string]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			panic(fmt.Sprintf("i18n: %s.json: %v", lang, err))
		}
		tables[lang] = m
	}
}

// Languages are the supported languages.
var Languages = []string{"en", "ar"}

// Dir returns the text direction for a language.
func Dir(lang string) string {
	if lang == "ar" {
		return "rtl"
	}
	return "ltr"
}

// T translates key into lang, falling back to English, then to the key.
// Arguments are substituted for {0}, {1}, ...
func T(lang, key string, args ...any) string {
	once.Do(load)
	s, ok := tables[lang][key]
	if !ok {
		if s, ok = tables["en"][key]; !ok {
			s = key
		}
	}
	for i, a := range args {
		s = strings.ReplaceAll(s, fmt.Sprintf("{%d}", i), fmt.Sprint(a))
	}
	return s
}

// Table returns all strings for a language (for the dashboard's script).
func Table(lang string) map[string]string {
	once.Do(load)
	out := map[string]string{}
	for k, v := range tables["en"] {
		out[k] = v
	}
	for k, v := range tables[lang] {
		out[k] = v
	}
	return out
}

// Keys returns the keys of a language (for completeness tests).
func Keys(lang string) []string {
	once.Do(load)
	var ks []string
	for k := range tables[lang] {
		ks = append(ks, k)
	}
	return ks
}
