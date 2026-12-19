// Package changelog is what each build of the bot brought, told to the
// people of the home: ℹ️ About → 📜 What's new, a message after an update
// (internal/telegram/changes.go) and the assistant's about_bot tool. The
// entries are written by hand in changelog.json, newest first, each in every
// language of the bot.
//
// The build number of a release is known only once the CI pipeline made it,
// after the commit that adds the entry. So a new entry is written without
// one, and the first release build that starts with it notes its own number
// for it (Stamp); the notes are kept with the settings of the bot.
package changelog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

//go:embed changelog.json
var raw []byte

// Entry is one change of the bot.
type Entry struct {
	// ID orders the entries: a new one gets the next number.
	ID int `json:"id"`
	// Date is the day it was released, local to the developer (Kyiv).
	Date string `json:"date"`
	// Build is the release build that brought it; "" when the file does not
	// say (Stamp fills it in) or for the first versions, before the builds
	// were numbered.
	Build string `json:"build,omitempty"`
	// Lines are the points of the change by language code.
	Lines map[string][]string `json:"lines"`
}

// Day is Date as a time (midnight UTC; zero when it does not parse).
func (e Entry) Day() time.Time {
	d, _ := time.Parse(time.DateOnly, e.Date)
	return d
}

// In returns the lines in lang, English when they are missing.
func (e Entry) In(lang domain.Language) []string {
	if l := e.Lines[string(lang)]; len(l) > 0 {
		return l
	}
	return e.Lines[string(domain.DefaultLanguage)]
}

// Book is the changelog with the build numbers noted for it.
type Book struct {
	entries []Entry
}

// Entries returns every entry, newest first.
func (b Book) Entries() []Entry { return b.entries }

// Latest is the newest entry (zero for an empty book).
func (b Book) Latest() Entry {
	if len(b.entries) == 0 {
		return Entry{}
	}
	return b.entries[0]
}

// Since returns the entries newer than id, newest first.
func (b Book) Since(id int) []Entry {
	var out []Entry
	for _, e := range b.entries {
		if e.ID > id {
			out = append(out, e)
		}
	}
	return out
}

// Until returns the book as it was at entry id: that entry and the older
// ones.
func (b Book) Until(id int) Book {
	var out []Entry
	for _, e := range b.entries {
		if e.ID <= id {
			out = append(out, e)
		}
	}
	return Book{entries: out}
}

// Parse reads the entries of the file and checks them: ids unique and
// descending, a date, and the same number of lines in every language of the
// bot.
func Parse(data []byte) ([]Entry, error) {
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("changelog: %w", err)
	}
	for i, e := range entries {
		if i > 0 && e.ID >= entries[i-1].ID {
			return nil, fmt.Errorf("changelog: entry %d is not older than entry %d", e.ID, entries[i-1].ID)
		}
		if e.Day().IsZero() {
			return nil, fmt.Errorf("changelog: entry %d: date %q", e.ID, e.Date)
		}
		n := len(e.Lines[string(domain.DefaultLanguage)])
		if n == 0 {
			return nil, fmt.Errorf("changelog: entry %d has no English lines", e.ID)
		}
		for _, lang := range domain.Languages {
			if len(e.Lines[string(lang)]) != n {
				return nil, fmt.Errorf("changelog: entry %d: %d lines in %s, %d in English", e.ID, len(e.Lines[string(lang)]), lang, n)
			}
		}
	}
	return entries, nil
}

// Load reads the changelog of this build: the build numbers noted (by
// entry id) fill in the entries the file gives none.
func Load(noted map[int]string) Book {
	entries, err := Parse(raw)
	if err != nil {
		// The test of the package keeps the file valid.
		panic(err)
	}
	return book(entries, noted)
}

func book(entries []Entry, noted map[int]string) Book {
	entries = slices.Clone(entries)
	for i := range entries {
		if entries[i].Build == "" {
			entries[i].Build = noted[entries[i].ID]
		}
	}
	return Book{entries: entries}
}

// Stamp notes the build number current for the entries newer than the
// newest one with a build in the file that have none noted yet: the release
// build that starts first with an entry is the one that brought it. A build
// that is not a release (current "") notes nothing. It returns the notes,
// and whether they changed.
func Stamp(noted map[int]string, current string) (map[int]string, bool) {
	entries, err := Parse(raw)
	if err != nil {
		panic(err)
	}
	return stamp(entries, noted, current)
}

func stamp(entries []Entry, noted map[int]string, current string) (map[int]string, bool) {
	if current == "" {
		return noted, false
	}
	out := make(map[int]string, len(noted)+1)
	for id, b := range noted {
		out[id] = b
	}
	changed := false
	for _, e := range entries {
		if e.Build != "" {
			break
		}
		if out[e.ID] == "" {
			out[e.ID] = current
			changed = true
		}
	}
	return out, changed
}
