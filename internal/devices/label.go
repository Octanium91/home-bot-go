package devices

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// FormatNumber renders a number without a needless fraction.
func FormatNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// ParamText renders a value of a param: yes / no, a number with its unit,
// an enum value in lang.
func ParamText(tr *i18n.Translator, lang domain.Language, p *Param, v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return tr.T(lang, "devices.yes")
		}
		return tr.T(lang, "devices.no")
	case float64:
		s := FormatNumber(x)
		if p.Unit != "" {
			s += " " + Clean(p.Unit, 12)
		}
		return s
	case string:
		if p.Type == TypeEnum {
			return p.ValueIn(lang, x)
		}
		return x
	}
	return fmt.Sprint(v)
}

// ActionLabel renders an action of v with its params: "Mode: auto"; the id
// when the device no longer has it.
func ActionLabel(tr *i18n.Translator, lang domain.Language, v *View, action string, params map[string]any) string {
	if v == nil || v.Manifest == nil {
		return action
	}
	def, ok := v.Manifest.Action(action)
	if !ok {
		return action
	}
	title := def.TitleIn(lang)
	var vals []string
	for i := range def.Params {
		p := &def.Params[i]
		if x, ok := params[p.ID]; ok {
			vals = append(vals, ParamText(tr, lang, p, x))
		}
	}
	if len(vals) > 0 {
		title += ": " + strings.Join(vals, ", ")
	}
	return title
}
