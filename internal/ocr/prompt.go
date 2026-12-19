package ocr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Limits of an answer (the schema enforces them for Ollama; Parse caps the
// answers of readers without a schema).
const (
	// maxTextRunes caps Extraction.Text so that a chatty model cannot blow up
	// the Telegram message that shows the result.
	maxTextRunes = 300
	// maxItems caps the services of one bill.
	maxItems = 20
	// maxItemNameRunes caps the name of one service of a bill.
	maxItemNameRunes = 60
)

// Prompt returns the instructions for reading the photo of req: basePrompt
// plus what is known about the photo (a meter, the meters of the home, or
// that it is a receipt) and, for an album, how its photos belong together.
func Prompt(req Request) string {
	var sb strings.Builder
	sb.WriteString(basePrompt)
	if n := len(req.Images); n > 1 {
		fmt.Fprintf(&sb, "\n\nThe %d images were sent together as one message, in this order. "+
			"When they are photos or screenshots of one bill (its pages, or parts of one long screen that may overlap), "+
			"read them as one receipt: list every service once, even when it shows on two images, "+
			"take the total printed on any of them and transcribe the key text of all of them. "+
			"When they show meters instead, answer \"kind\": \"meter\" for the first image.", n)
	}
	if req.Receipt {
		// Nothing about meters: the photo is none.
		sb.WriteString("\n\nThe user says this is the receipt of a payment for home utilities: answer \"kind\": \"receipt\" and read it as one.")
		return sb.String()
	}
	if req.Meter {
		sb.WriteString("\n\nThe user says this photo shows a utility meter: answer \"kind\": \"meter\" and read its main register.")
	}
	if len(req.Meters) > 0 {
		names := make([]string, 0, len(req.Meters))
		for _, m := range req.Meters {
			names = append(names, `"`+string(m)+`"`)
		}
		sb.WriteString("\nThe home has only these meters: " + strings.Join(names, ", ") + "; \"meter_type\" of a meter photo is one of them.")
	}
	return sb.String()
}

// basePrompt instructs the vision model. It is deliberately explicit
// about the JSON contract because the schema in Schema constrains
// the shape of the answer but not its meaning (which number is the total,
// which digits of a meter are decimals, ...). The fields are described in
// the order the schema makes the model write them: what the photo is and
// what it says first, the figures after.
const basePrompt = `You are an assistant that reads photos of household utility documents for a home-management app.
The photo is either
(a) a utility bill, payment receipt or invoice (electricity, gas, water, heating, internet, ...), or a screenshot of a message that lists what to pay for the utilities, or
(b) the display of a utility meter (electricity, gas, cold water, hot water, heating).
Text on the document may be in Ukrainian, Russian or English.

Answer with a single JSON object and nothing else. Fields, in this order:
- "kind": "receipt" for a bill / receipt / invoice / such a message, "meter" for a meter display, "unknown" if the photo is neither.
- "text": a short transcription (at most 300 characters) of the key text you can read: provider name, account number, period, services and their amounts, total.
- "meter_type": for a meter: "electricity", "gas", "water_cold" (blue), "water_hot" (red), or "heating"; for a two-zone (day/night) electricity meter the zone its display shows: "electricity_day" (T1, tariff 1, 1.8.1, a sun) or "electricity_night" (T2, tariff 2, 1.8.2, a moon); null for a receipt.
- "reading": for a meter, the value shown on the main register as a number, without leading zeros (00123.45 is 123.45). Digits printed in red, in a differently coloured frame or after a comma are decimals: write them after a dot (e.g. 12345.678). null for a receipt.
- "category": for a receipt, the utility type: "utilities" for one bill that covers several utilities at once, otherwise "electricity", "gas", "water", "heating", "internet" or "other"; null for a meter.
- "currency": "UAH", "USD" or "EUR". The symbols "₴", "грн", "грн." and the word "гривня" mean UAH. null when not visible.
- "date": the payment or document date as "YYYY-MM-DD"; null when not visible.
- "period": for a receipt, the month the bill is for as "YYYY-MM" when it is printed (e.g. "за вересень 2026", "період: 09.2026", "за сентябрь 2026"); null otherwise.
- "items": when the receipt lists several services with their own amounts (electricity, gas, gas distribution, water, sewage, heating, garbage removal, building maintenance, internet, ...), one entry per service, never the total itself: {"name": the service as printed, "category": "electricity", "gas", "water", "heating", "internet" or "other", "amount": its amount as a number}; an empty list otherwise. Never invent a service or an amount.
- "amount": for a receipt, the total printed on it (look for "Всього до сплати", "До сплати", "Сума", "Разом", "Итого", "К оплате", "Total") as a number; null when no total is printed (do not add the items up yourself) and for a meter.
- "confidence": a number from 0 to 1 describing how sure you are about the extracted values.

Rules: use null for anything you cannot read; never guess an amount or a reading that is not visible; use a dot as the decimal separator and no thousands separators; do not add comments, Markdown or explanations.`

// field is one property of an object schema.
type field struct {
	name   string
	schema any
}

// object is a JSON object whose keys keep their order. A Go map would be
// marshalled with sorted keys, and the grammar Ollama (llama.cpp) builds
// from a schema makes the model write the properties in the order they are
// listed.
type object []field

// MarshalJSON implements json.Marshaler.
func (o object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(f.name)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(f.schema)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// objectSchema is the schema of an object with every field required, in
// the given order.
func objectSchema(fields object) object {
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	return object{{"type", "object"}, {"properties", fields}, {"required", names}}
}

// nullable is "this type or null".
func nullable(typ string) map[string]any {
	return map[string]any{"type": []string{typ, "null"}}
}

// Schema is the JSON shape of the answer; Ollama receives it in the
// "format" field of /api/generate and constrains the model output to it
// (structured outputs). It mirrors Extraction / rawExtraction and the prompt
// above, field for field and in the same order.
//
// Nullable enums are expressed with anyOf so that the grammar generated by
// Ollama (llama.cpp json-schema-to-grammar) stays simple and unambiguous.
var Schema = objectSchema(object{
	{"kind", map[string]any{"type": "string", "enum": []string{KindReceipt, KindMeter, KindUnknown}}},
	{"text", map[string]any{"type": "string", "maxLength": maxTextRunes}},
	{"meter_type", nullableEnum(meterTypeNames()...)},
	{"reading", nullable("number")},
	{"category", nullableEnum(utilityCategoryNames()...)},
	{"currency", nullableEnum(string(domain.CurrencyUAH), string(domain.CurrencyUSD), string(domain.CurrencyEUR))},
	{"date", nullable("string")},
	{"period", nullable("string")},
	{"items", map[string]any{
		"type":     "array",
		"maxItems": maxItems,
		"items": objectSchema(object{
			{"name", map[string]any{"type": "string", "maxLength": maxItemNameRunes}},
			{"category", nullableEnum(itemCategoryNames()...)},
			{"amount", nullable("number")},
		}),
	}},
	{"amount", nullable("number")},
	{"confidence", map[string]any{"type": "number", "minimum": 0, "maximum": 1}},
})

// nullableEnum builds a JSON-schema fragment for "one of these strings, or
// null".
func nullableEnum(values ...string) map[string]any {
	return map[string]any{
		"anyOf": []map[string]any{
			{"type": "string", "enum": values},
			{"type": "null"},
		},
	}
}

// utilityCategoryNames lists domain.UtilityCategories as strings.
func utilityCategoryNames() []string {
	out := make([]string, 0, len(domain.UtilityCategories))
	for _, c := range domain.UtilityCategories {
		out = append(out, string(c))
	}
	return out
}

// itemCategoryNames lists the categories of one service of a bill: every
// utility category but the "several at once" one.
func itemCategoryNames() []string {
	out := make([]string, 0, len(domain.UtilityCategories))
	for _, c := range domain.UtilityCategories {
		if c != domain.CategoryUtilities {
			out = append(out, string(c))
		}
	}
	return out
}

// meterTypeNames lists domain.AllMeterTypes as strings.
func meterTypeNames() []string {
	out := make([]string, 0, len(domain.AllMeterTypes))
	for _, m := range domain.AllMeterTypes {
		out = append(out, string(m))
	}
	return out
}
