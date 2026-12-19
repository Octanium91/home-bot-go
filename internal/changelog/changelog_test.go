package changelog

import (
	"maps"
	"strings"
	"testing"
)

// TestFile: the changelog of the build is valid, so Load cannot panic.
func TestFile(t *testing.T) {
	entries, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 || entries[len(entries)-1].ID != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	for _, e := range entries {
		for lang, lines := range e.Lines {
			for _, l := range lines {
				if strings.TrimSpace(l) == "" || strings.Contains(l, "\n") {
					t.Errorf("entry %d %s: line %q", e.ID, lang, l)
				}
			}
		}
	}
	b := Load(nil)
	if old := b.Until(b.Latest().ID - 1); len(old.Entries()) != len(entries)-1 || old.Latest().ID != entries[1].ID || len(b.Until(0).Entries()) != 0 {
		t.Errorf("Until: %d entries, latest %d", len(old.Entries()), old.Latest().ID)
	}
	if b.Latest().ID != entries[0].ID || len(b.Since(b.Latest().ID-1)) != 1 {
		t.Errorf("latest %d", b.Latest().ID)
	}
}

// TestParse turns away what the bot could not show.
func TestParse(t *testing.T) {
	for name, data := range map[string]string{
		"order":   `[{"id":1,"date":"2026-01-01","lines":{"en":["a"],"uk":["a"],"ru":["a"]}},{"id":2,"date":"2026-01-02","lines":{"en":["b"],"uk":["b"],"ru":["b"]}}]`,
		"date":    `[{"id":1,"date":"soon","lines":{"en":["a"],"uk":["a"],"ru":["a"]}}]`,
		"english": `[{"id":1,"date":"2026-01-01","lines":{"uk":["a"],"ru":["a"]}}]`,
		"lines":   `[{"id":1,"date":"2026-01-01","lines":{"en":["a","b"],"uk":["a"],"ru":["a","b"]}}]`,
	} {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestStamp: the entries newer than the last numbered one get the build
// that starts first with them, once; a local build notes nothing.
func TestStamp(t *testing.T) {
	entries := []Entry{{ID: 4}, {ID: 3}, {ID: 2, Build: "7"}, {ID: 1}}
	noted, changed := stamp(entries, map[int]string{3: "8"}, "9")
	if !changed || !maps.Equal(noted, map[int]string{3: "8", 4: "9"}) {
		t.Errorf("noted = %v %v", noted, changed)
	}
	if again, changed := stamp(entries, noted, "10"); changed || again[4] != "9" {
		t.Errorf("again = %v %v", again, changed)
	}
	if _, changed := stamp(entries, nil, ""); changed {
		t.Error("a local build noted itself")
	}
	b := book(entries, noted)
	if b.Entries()[0].Build != "9" || b.Entries()[2].Build != "7" || b.Entries()[3].Build != "" {
		t.Errorf("book = %+v", b.Entries())
	}
	if entries[0].Build != "" {
		t.Error("book changed the entries it was given")
	}
	e := Entry{Lines: map[string][]string{"en": {"x"}}}
	if e.In("uk")[0] != "x" {
		t.Error("no English fallback")
	}
}
