package stt

import (
	"strings"
	"unicode"
)

// maxPromptRunes bounds the vocabulary hint: a Whisper model reads at most
// 224 tokens of text before the audio and drops the beginning of a longer
// one.
const maxPromptRunes = 400

// Prompt makes the vocabulary hint of a transcription from words the
// speaker is likely to say (the names of the home's lists and meters, what
// is on the shopping list): one line, each word once, the first ones kept
// when there are too many. "" for no words.
func Prompt(words []string) string {
	var (
		sb   strings.Builder
		seen = map[string]bool{}
		n    int
	)
	for _, w := range words {
		w = strings.Join(strings.Fields(w), " ")
		w = strings.Trim(w, ".,;:!? ")
		key := strings.ToLower(w)
		size := len([]rune(w))
		if w == "" || seen[key] || size > 60 {
			continue
		}
		if n+size+2 > maxPromptRunes {
			break
		}
		seen[key] = true
		if n > 0 {
			sb.WriteString(", ")
			n += 2
		}
		sb.WriteString(w)
		n += size
	}
	if n == 0 {
		return ""
	}
	return sb.String() + "."
}

// madeUp are what Whisper models write for silence and noise: the credits
// and the goodbyes of the subtitles they learned from. A message that is
// nothing but one of them was not said (the letters and digits only, lower
// case).
var madeUp = map[string]bool{}

// madeUpParts are never said in a voice message to a home bot: a
// transcription that holds one is made up whatever else is in it.
var madeUpParts = []string{
	"субтитры сделал", "субтитры создавал", "субтитры делал", "субтитры подготовил", "редактор субтитров",
	"корректор субтитров", "субтитри зробив", "субтитри створив", "субтитрував",
	"amara org", "subtitles by", "subtitled by", "transcribed by", "captioned by",
}

func init() {
	for _, s := range []string{
		"Thanks for watching", "Thank you for watching", "Thanks for watching!", "Thank you so much for watching",
		"Please subscribe", "Subscribe to my channel", "Like and subscribe", "See you next time", "See you in the next video",
		"Bye", "Bye bye", "You", "Thank you", "The end", "Music", "Applause", "Silence", "Blank audio",
		"Дякую за перегляд", "Дякую за увагу", "Дякуємо за перегляд", "Дякую за перегляд і до зустрічі",
		"Підписуйтесь на канал", "До зустрічі", "До побачення", "Далі буде", "Музика",
		"Спасибо за просмотр", "Спасибо за внимание", "Благодарю за просмотр", "Подписывайтесь на канал", "Подписывайтесь на мой канал",
		"Продолжение следует", "До новых встреч", "До свидания", "Всем пока", "Пока", "Музыка", "Аплодисменты",
	} {
		madeUp[letters(s)] = true
	}
}

// letters keeps the letters and digits of s, lower case, one space between
// the words.
func letters(s string) string {
	f := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return strings.Join(f, " ")
}

// Clean returns what was said in a transcription: the text trimmed, ""
// when it holds no words or only what such models make up on silence
// ("Thanks for watching", "Субтитры сделал …", "[BLANK_AUDIO]").
func Clean(text string) string {
	text = strings.TrimSpace(text)
	said := letters(stripNotes(text))
	if said == "" || madeUp[said] {
		return ""
	}
	for _, p := range madeUpParts {
		if strings.Contains(said, p) {
			return ""
		}
	}
	return text
}

// stripNotes drops the notes about sounds a model writes in brackets,
// parentheses or asterisks: "[BLANK_AUDIO]", "(music)", "*sighs*".
func stripNotes(s string) string {
	var (
		sb    strings.Builder
		until rune
	)
	for _, r := range s {
		switch {
		case until != 0:
			if r == until {
				until = 0
			}
		case r == '[':
			until = ']'
		case r == '(':
			until = ')'
		case r == '*':
			until = '*'
		default:
			sb.WriteRune(r)
		}
	}
	if until != 0 {
		// A bracket that never closes is not a note.
		return s
	}
	return sb.String()
}
