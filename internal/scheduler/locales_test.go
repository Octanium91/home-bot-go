package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestNotifyCataloguesConsistent verifies the three notify.<lang>.json files
// owned by this package: identical key sets, every key prefixed with
// "notify.", and plural messages carrying the forms their language needs.
// It deliberately checks only this area, so it stays green while other
// areas are being written.
func TestNotifyCataloguesConsistent(t *testing.T) {
	dir := filepath.Join("..", "i18n", "locales")
	keys := map[string][]string{}
	plural := map[string]map[string]map[string]bool{} // lang -> id -> forms

	for _, lang := range []string{"en", "uk", "ru"} {
		path := filepath.Join(dir, "notify."+lang+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		plural[lang] = map[string]map[string]bool{}
		for id, v := range raw {
			if !strings.HasPrefix(id, "notify.") {
				t.Errorf("%s: key %q is not prefixed with notify.", lang, id)
			}
			keys[lang] = append(keys[lang], id)
			var forms map[string]string
			if err := json.Unmarshal(v, &forms); err == nil {
				plural[lang][id] = map[string]bool{}
				for form, text := range forms {
					plural[lang][id][form] = true
					if strings.TrimSpace(text) == "" {
						t.Errorf("%s: %s.%s is empty", lang, id, form)
					}
				}
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				t.Errorf("%s: %s is neither a string nor a plural object", lang, id)
			} else if strings.TrimSpace(s) == "" {
				t.Errorf("%s: %s is empty", lang, id)
			}
		}
		sort.Strings(keys[lang])
	}

	if len(keys["en"]) == 0 {
		t.Fatal("no English notify keys")
	}
	for _, lang := range []string{"uk", "ru"} {
		if strings.Join(keys[lang], ",") != strings.Join(keys["en"], ",") {
			t.Errorf("%s key set differs from en:\n en: %v\n %s: %v", lang, keys["en"], lang, keys[lang])
		}
		// Every plural id in English must be plural in the other languages
		// with the full Slavic form set.
		for id := range plural["en"] {
			forms := plural[lang][id]
			for _, f := range []string{"one", "few", "many", "other"} {
				if !forms[f] {
					t.Errorf("%s: plural %s lacks form %q", lang, id, f)
				}
			}
		}
	}
	for id, forms := range plural["en"] {
		for _, f := range []string{"one", "other"} {
			if !forms[f] {
				t.Errorf("en: plural %s lacks form %q", id, f)
			}
		}
	}
}
