// Package i18n provides message translation for the three supported UI
// languages (English, Ukrainian, Russian) on top of go-i18n.
//
// Message catalogues live in locales/<area>.<lang>.json and are embedded into
// the binary. The <area> prefix only groups files by owning package (core,
// bot, finance, notify, inverter); all files of one language are merged into
// a single namespace, so message ids must be unique across areas.
//
// JSON format (go-i18n v2):
//
//	{
//	  "welcome": "Hello, {{.Name}}!",
//	  "days_overdue": {
//	    "one":   "{{.Count}} day overdue",
//	    "few":   "{{.Count}} days overdue",
//	    "many":  "{{.Count}} days overdue",
//	    "other": "{{.Count}} days overdue"
//	  }
//	}
//
// Plural forms: English uses one/other; Ukrainian and Russian use
// one/few/many/other. T never fails: a missing id yields the id itself so a
// missing translation is visible instead of crashing the bot.
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"

	goi18n "github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

//go:embed locales/*.json
var localesFS embed.FS

// Translator resolves message ids for a language.
type Translator struct {
	bundle     *goi18n.Bundle
	localizers map[domain.Language]*goi18n.Localizer
	keys       map[domain.Language]map[string]struct{}
}

// New loads the embedded catalogues.
func New() (*Translator, error) {
	return NewFromFS(localesFS, "locales")
}

// NewFromFS loads every "<area>.<lang>.json" file found in dir of fsys.
func NewFromFS(fsys fs.FS, dir string) (*Translator, error) {
	bundle := goi18n.NewBundle(language.English)
	bundle.RegisterUnmarshalFunc("json", json.Unmarshal)

	t := &Translator{
		bundle:     bundle,
		localizers: make(map[domain.Language]*goi18n.Localizer, len(domain.Languages)),
		keys:       make(map[domain.Language]map[string]struct{}, len(domain.Languages)),
	}
	for _, l := range domain.Languages {
		t.keys[l] = make(map[string]struct{})
	}

	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("i18n: read locales dir: %w", err)
	}
	loaded := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		lang, ok := langFromFilename(name)
		if !ok {
			slog.Warn("i18n: skipping locale file with unknown language", "file", name)
			continue
		}
		data, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("i18n: read %s: %w", name, err)
		}
		// go-i18n derives the language tag from the file name, so we pass a
		// synthetic "<area>.<lang>.json" path regardless of the real dir.
		mf, err := bundle.ParseMessageFileBytes(data, name)
		if err != nil {
			return nil, fmt.Errorf("i18n: parse %s: %w", name, err)
		}
		for _, m := range mf.Messages {
			t.keys[lang][m.ID] = struct{}{}
		}
		loaded++
	}
	if loaded == 0 {
		return nil, fmt.Errorf("i18n: no locale files found in %s", dir)
	}
	for _, l := range domain.Languages {
		t.localizers[l] = goi18n.NewLocalizer(bundle, string(l), string(domain.DefaultLanguage))
	}
	return t, nil
}

// langFromFilename extracts "uk" from "bot.uk.json".
func langFromFilename(name string) (domain.Language, bool) {
	parts := strings.Split(strings.TrimSuffix(name, ".json"), ".")
	if len(parts) < 2 {
		return "", false
	}
	return domain.ParseLanguage(parts[len(parts)-1])
}

// T translates id for lang, applying the optional template data. Missing
// ids return the id itself (and log at debug level).
func (t *Translator) T(lang domain.Language, id string, data ...map[string]any) string {
	var td map[string]any
	if len(data) > 0 {
		td = data[0]
	}
	return t.localize(lang, id, td, nil)
}

// N translates a plural message; the count is available in templates as
// {{.Count}} in addition to any data passed.
func (t *Translator) N(lang domain.Language, id string, count int, data ...map[string]any) string {
	td := map[string]any{"Count": count}
	if len(data) > 0 {
		for k, v := range data[0] {
			td[k] = v
		}
	}
	return t.localize(lang, id, td, count)
}

func (t *Translator) localize(lang domain.Language, id string, data map[string]any, plural any) string {
	if !lang.Valid() {
		lang = domain.DefaultLanguage
	}
	loc, ok := t.localizers[lang]
	if !ok {
		return id
	}
	cfg := &goi18n.LocalizeConfig{MessageID: id, TemplateData: data}
	if plural != nil {
		cfg.PluralCount = plural
	}
	s, err := loc.Localize(cfg)
	if err != nil || s == "" {
		slog.Debug("i18n: missing translation", "lang", lang, "id", id, "err", err)
		if s == "" {
			return id
		}
	}
	return s
}

// Has reports whether the language defines the id (without fallback).
func (t *Translator) Has(lang domain.Language, id string) bool {
	_, ok := t.keys[lang][id]
	return ok
}

// Keys returns the sorted message ids defined for the language.
func (t *Translator) Keys(lang domain.Language) []string {
	out := make([]string, 0, len(t.keys[lang]))
	for k := range t.keys[lang] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LanguageName returns the self-name of a language for language pickers.
func LanguageName(l domain.Language) string {
	switch l {
	case domain.LangUK:
		return "Українська"
	case domain.LangRU:
		return "Русский"
	default:
		return "English"
	}
}
