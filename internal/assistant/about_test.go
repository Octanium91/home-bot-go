package assistant

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// TestAboutBot: with the changelog the assistant has about_bot, which
// names the build that runs and the entries in the language of the
// question.
func TestAboutBot(t *testing.T) {
	f := newFixture()
	m := &scripted{}
	f.ask(m, f.home, "сколько отключений вчера?")
	if slices.Contains(m.tools[0], "about_bot") {
		t.Fatal("about_bot offered without the changelog")
	}

	// Every entry after build 29 noted as build 31; the changelog as it was
	// at entry 21 and its rows down to build 27, however many entries came
	// since (a tool's answer is cut at maxResultChars, and entries grow).
	noted, _ := changelog.Stamp(nil, "31")
	book := changelog.Load(noted).Until(21)
	limit := book.Latest().ID - 17
	f.a.SetChanges(&book, func() buildinfo.Info {
		return buildinfo.Info{Number: "30", Commit: "abcdef0123", Release: true, Date: at(13, 10, 0), Started: at(13, 11, 0)}
	})
	m = &scripted{replies: []llm.Message{call("about_bot", map[string]any{"limit": limit}), {Content: "Сборка 30."}}}
	r := f.ask(m, f.observer, "Яка в тебе версія?")
	if r.Status != StatusOK || len(r.Steps) != 1 || !slices.Contains(m.tools[0], "about_bot") {
		t.Fatalf("result = %+v", r)
	}
	res := r.Steps[0].Result
	for _, want := range []string{"Running: build 30, commit abcdef0.", "Built 2026-11-13 10:00 Fri; running since 2026-11-13 11:00 Fri.",
		"| 31 | 2026-12-05 | 🔧 Під капотом", "| 31 | 2026-12-05 | Бот знає свою версію", "| 29 | 2026-12-05 | Вечірнє зведення",
		"| 27 | 2026-12-05 | Асистент веде списки", fmt.Sprintf("Shown %d of ", limit)} {
		if !strings.Contains(res, want) {
			t.Errorf("the result lacks %q:\n%s", want, res)
		}
	}
	if !strings.Contains(m.sent[0][0].Content, "about_bot") {
		t.Error("the prompt does not point at about_bot")
	}
}
