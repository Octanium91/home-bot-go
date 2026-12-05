package assistant

import (
	"context"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// about.go is the about_bot tool: which build of the bot runs and what the
// builds brought (internal/changelog), so a person can ask "which version
// are you?" or "what is new?".

// SetChanges gives the assistant the changelog and the build that runs;
// without it the about_bot tool is not offered.
func (a *Assistant) SetChanges(book *changelog.Book, build func() buildinfo.Info) {
	a.changes, a.build = book, build
}

func aboutTool() *tool {
	return &tool{about: true, def: llm.Tool{Name: "about_bot",
		Description: "The bot itself: the build (version) that runs, when it was built and started, and its changelog: " +
			"what each build brought, newest first.",
		Parameters: object(map[string]any{
			"limit": map[string]any{"type": "integer", "description": "changelog entries to show, default 5"},
		})},
		run: toolAboutBot}
}

func toolAboutBot(_ context.Context, e *env, args map[string]any) (*table, error) {
	n, err := intArg(args, "limit", 5)
	if err != nil {
		return nil, err
	}
	t := &table{headers: []string{"build", "date", "changes"}}
	i := e.a.build()
	version := "a local or test build (not a release)"
	if i.Release {
		version = "build " + i.Number
	}
	t.note("Running: %s, commit %s.", version, orUnknown(i.ShortCommit()))
	if !i.Date.IsZero() {
		t.note("Built %s; running since %s.", e.localTime(i.Date), e.localTime(i.Started))
	}
	t.note("The changelog, newest first; a build \"next\" is not released yet, \"-\" is before the builds were numbered.")
	for _, entry := range e.a.changes.Entries() {
		build := entry.Build
		if build == "" {
			build = "next"
		}
		t.add(build, entry.Date, strings.Join(entry.In(e.lang), " "))
	}
	t.keepFirst(min(max(n, 1), maxListRows))
	return t, nil
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
