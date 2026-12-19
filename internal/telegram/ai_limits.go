package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// ai_limits.go keeps the requests to the paid models within the limits the
// owner of the home set (domain.AILimits; none by default, set on the AI
// usage screen, settings_ai.go). The check is made here, in Go, before a
// model is asked, with one sum over the usage ledger; a home without limits
// and a provider of the home's own machine (Ollama, the local speech
// server: domain.AILocalProviders) are never checked nor stopped.
//
// What is counted is requests, as the ledger counts them (a question to the
// assistant is one per round), failed ones too: a number everybody
// understands and the same one the screen shows; tokens differ a hundred
// times between a voice message and a photo, and nobody can tell how many a
// question will take before it is asked. The check comes before the
// request, so requests that run at the same moment, or the rounds of one
// question, may pass a limit by a few. A ledger that cannot be read stops
// nothing.
//
// A feature that is stopped degrades, it does not break: the assistant and
// the voice messages say that the limit is reached and when it starts anew,
// the digests leave their AI parts out (those of the day already written
// stay), a photo or a file goes to the reader of the home's server when
// there is one and else to its card, to be typed by hand, and the events of
// the city are not searched for. The first time a limit stops something in
// its day or month the owner is told, once (ai_limit_notices), and the
// journal keeps it (ai_limit_reached).

// limitReason prefixes the reason of a reader stopped by a limit in the
// failures of a photo: "gemini:limit_home_day".
const limitReason = "limit_"

// aiLimitError is the failure of a reader that was not asked because of a
// limit.
type aiLimitError struct{ kind domain.AILimitKind }

func (e *aiLimitError) Error() string {
	return "the AI limit of the home is reached: " + string(e.kind)
}

// aiUsed sums what the home has used of its limits today and this month.
func (b *Bot) aiUsed(ctx context.Context, home *domain.User, actorID int64) (domain.AIUsed, bool) {
	used, err := b.deps.Repos.AIUsage.Used(ctx, home.ID, actorID, aiusage.Local(b.now(), home.Location()))
	if err != nil {
		b.log.Warn("telegram: sum the AI usage for the limits", "home", home.ID, "err", err)
		return used, false
	}
	return used, true
}

// aiBlocked returns the limit that stops a request of the feature to the
// provider for the person actorID (0: the home itself), "" when the request
// may go. A request that is stopped tells the owner (aiLimitHit).
func (b *Bot) aiBlocked(ctx context.Context, home *domain.User, s *domain.HomeSettings, actorID int64, feature domain.AIFeature, provider string) domain.AILimitKind {
	if !s.AILimits.Any() || !aiusage.Billed(provider) || b.deps.Repos.AIUsage == nil {
		return ""
	}
	used, ok := b.aiUsed(ctx, home, actorID)
	if !ok {
		return ""
	}
	kind := s.AILimits.Reached(used, actorID != 0)
	if kind != "" {
		b.aiLimitHit(ctx, home, s, kind, used, actorID, feature)
	}
	return kind
}

// aiSearchBlocked reports whether the home may send no more requests with
// Google Search this month.
func (b *Bot) aiSearchBlocked(ctx context.Context, home *domain.User, s *domain.HomeSettings, actorID int64, feature domain.AIFeature) bool {
	if s.AILimits.SearchesMonth <= 0 || b.deps.Repos.AIUsage == nil {
		return false
	}
	used, ok := b.aiUsed(ctx, home, actorID)
	if !ok || !s.AILimits.SearchReached(used) {
		return false
	}
	b.aiLimitHit(ctx, home, s, domain.AILimitSearches, used, actorID, feature)
	return true
}

// aiLimitHit tells the owner of the home that a limit stopped a request,
// the first time in the limit's day or month only, with a button to the
// limits, and journals it.
func (b *Bot) aiLimitHit(ctx context.Context, home *domain.User, s *domain.HomeSettings, kind domain.AILimitKind, used domain.AIUsed, actorID int64, feature domain.AIFeature) {
	period := aiusage.Local(b.now(), home.Location())
	if kind.Monthly() {
		period = aiusage.MonthStart(period)
	}
	sctx, cancel := storeCtx(ctx)
	first, err := b.deps.Repos.AIUsage.LimitNotice(sctx, home.ID, kind, period)
	cancel()
	if err != nil {
		b.log.Warn("telegram: note an AI limit reached", "home", home.ID, "limit", kind, "err", err)
		return
	}
	if !first {
		return
	}
	limit := s.AILimits.Of(kind)
	b.log.Info("telegram: an AI limit is reached", "home", home.ID, "limit", kind, "value", limit, "actor", actorID, "feature", feature)
	journal.Record(context.WithoutCancel(ctx), b.deps.Repos.Journal, domain.JournalEntry{
		UserID: home.ID, ActorID: actorID, Category: domain.JournalBot, Type: domain.EntryAILimitReached, OccurredAt: b.now(),
		Details: map[string]any{"limit": string(kind), "value": limit, "used": used.Of(kind), "feature": string(feature)},
	})
	if home.ChatID == 0 {
		return
	}
	lang := home.Lang()
	text := b.t(lang, "bot.ai_limit.notice."+string(kind), map[string]any{"Limit": limit, "Name": b.memberName(ctx, home, actorID)})
	kb := keyboard(row(btn(b.t(lang, "bot.settings.ai.btn_limits"), cbSet+"aiu:l")))
	if err := b.sendText(ctx, home.ChatID, text+"\n"+b.t(lang, "bot.ai_limit.notice_what"), kb); err != nil {
		b.log.Warn("telegram: tell the owner about an AI limit", "home", home.ID, "err", err)
	}
}

// memberName names a person of the home for its owner.
func (b *Bot) memberName(ctx context.Context, home *domain.User, actorID int64) string {
	if actorID == home.ID {
		return home.DisplayName()
	}
	if people, err := b.deps.Home.Members(ctx, home.ID, true); err == nil {
		for _, p := range people {
			if p.ID == actorID {
				return p.DisplayName()
			}
		}
	}
	return b.t(home.Lang(), "bot.settings.ai.someone")
}

// aiLimitText tells a person that the limit stopped what they asked for,
// and when it starts anew.
func (b *Bot) aiLimitText(lang domain.Language, kind domain.AILimitKind) string {
	return b.t(lang, "bot.ai_limit."+string(kind))
}

// withinLimits leaves out the readers a limit stops, and returns them as
// failures.
func (b *Bot) withinLimits(ctx context.Context, home *domain.User, s *domain.HomeSettings, actorID int64, readers []ocr.Reader) ([]ocr.Reader, []ocr.Failure) {
	var (
		out     []ocr.Reader
		stopped []ocr.Failure
	)
	for _, r := range readers {
		if kind := b.aiBlocked(ctx, home, s, actorID, domain.AIOCR, r.Name()); kind != "" {
			stopped = append(stopped, ocr.Failure{Reader: r.Name(), Err: &aiLimitError{kind: kind}})
			continue
		}
		out = append(out, r)
	}
	return out, stopped
}

// failureReason is the reason of a reader's failure on the card of a
// photo: the limit that stopped it, else ocr.Reason.
func failureReason(err error) string {
	var le *aiLimitError
	if errors.As(err, &le) {
		return limitReason + string(le.kind)
	}
	return ocr.Reason(err)
}

// limitNote tells that a limit stopped a reader of the photo, "" when none
// did: everybody who sent a photo reads it, not only the owner.
func (b *Bot) limitNote(lang domain.Language, failures []string) string {
	for _, f := range failures {
		if _, reason, _ := strings.Cut(f, ":"); strings.HasPrefix(reason, limitReason) {
			return b.aiLimitText(lang, domain.AILimitKind(strings.TrimPrefix(reason, limitReason)))
		}
	}
	return ""
}
