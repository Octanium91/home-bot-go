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

// CondText renders a condition of a schedule: "grid on", "battery ≥ 50%",
// "Door: closed"; with now (not nil) also the value it was checked
// against.
func CondText(tr *i18n.Translator, lang domain.Language, v *View, c domain.ScheduleCondition, now *string) string {
	var text, was string
	switch c.Kind {
	case domain.CondGrid:
		text = tr.T(lang, "devices.cond_grid_"+c.Value)
		if now != nil && *now != "" {
			was = tr.T(lang, "devices.cond_grid_is_"+*now)
		}
	case domain.CondBatteryMin, domain.CondBatteryMax:
		text = tr.T(lang, "devices.cond_"+c.Kind, map[string]any{"N": c.Number})
		if now != nil && *now != "" {
			was = *now + "%"
		}
	case domain.CondState:
		title, value := c.State, c.Value
		var def *StateDef
		if v != nil && v.Manifest != nil {
			for i := range v.Manifest.States {
				if v.Manifest.States[i].ID == c.State {
					def = &v.Manifest.States[i]
				}
			}
		}
		render := func(x string) string {
			switch {
			case def == nil:
				return x
			case def.Type == TypeBool && x == "true":
				return tr.T(lang, "devices.yes")
			case def.Type == TypeBool && x == "false":
				return tr.T(lang, "devices.no")
			}
			return def.ValueIn(lang, x)
		}
		if def != nil {
			title = def.TitleIn(lang)
		}
		text = title + ": " + render(value)
		if now != nil && *now != "" {
			was = render(*now)
		}
	default:
		text = c.Kind
	}
	if now == nil {
		return text
	}
	if was == "" {
		was = tr.T(lang, "devices.cond_unknown")
	}
	return tr.T(lang, "devices.cond_was", map[string]any{"Cond": text, "Now": was})
}
