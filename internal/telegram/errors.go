package telegram

import (
	"context"
	"errors"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// errorMessage translates an error from a service / repository / driver into
// the message shown to the user:
//
//   - *service.ValidationError with a reason that has a
//     "bot.validation.<reason>" message -> that message;
//   - any other domain.ErrValidation (domain parsers) -> core.invalid_number;
//   - domain.ErrDeviceUnreachable, ErrFeatureDisabled, ErrNotFound and
//     context deadlines -> dedicated bot.err.* messages;
//   - everything else -> core.error_generic.
//
// The reason lookup uses the English catalogue as the reference so that a
// missing translation falls back through go-i18n instead of hiding the
// reason.
func (b *Bot) errorMessage(lang domain.Language, err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, domain.ErrValidation):
		if reason := service.ValidationReason(err); reason != "" {
			if id := "bot.validation." + reason; b.tr.Has(domain.DefaultLanguage, id) {
				return b.t(lang, id)
			}
		}
		return b.t(lang, "core.invalid_number")
	case errors.Is(err, domain.ErrDeviceUnreachable):
		return b.t(lang, "bot.err.unreachable")
	case errors.Is(err, domain.ErrFeatureDisabled):
		return b.t(lang, "bot.err.feature_disabled")
	case errors.Is(err, domain.ErrNotFound):
		return b.t(lang, "bot.err.not_found")
	case errors.Is(err, context.DeadlineExceeded):
		return b.t(lang, "bot.err.timeout")
	default:
		return b.t(lang, "core.error_generic")
	}
}
