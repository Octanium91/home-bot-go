package telegram

import (
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/assistant"
	"github.com/Octanium91/home-bot-go/internal/linkread"
)

// assistant_talk.go is what the bot keeps of a person's conversation with
// the assistant, in its memory and for that person alone: the last turns
// (the short memory the owner may pick, domain.AssistantMemoryShort), the
// links they sent lately and a message they forwarded and have not asked
// about yet. Nothing of it is shared between the people of a home, written
// to the database or kept over a restart; the lasting memory
// (domain.AssistantMemoryLog) is read from the log of the assistant
// instead. It also reads what a Telegram message brings besides its text:
// the message it replies to and the links of both.

const (
	// shortTurns and shortFor bound the short memory: the last turns of
	// the last minutes.
	shortTurns = 4
	shortFor   = 20 * time.Minute
	// logTurns and logFor bound the lasting memory read from the log.
	logTurns = 6
	logFor   = 12 * time.Hour
	// linksKept and linksFor bound the links remembered.
	linksKept = 5
	linksFor  = time.Hour
	// forwardFor is how long a forwarded message waits for its question.
	forwardFor = 20 * time.Minute
	// maxQuotedRunes bounds a quoted or forwarded message kept.
	maxQuotedRunes = 1500
)

// talkLink is a link a person sent; id names it on a button.
type talkLink struct {
	id  int
	url string
	at  time.Time
}

// talkTurn is one question with its answer; messageID is the message of
// the answer.
type talkTurn struct {
	question, answer string
	messageID        int
	at               time.Time
}

// talk is the conversation of one person.
type talk struct {
	turns []talkTurn
	links []talkLink
	// forwarded is a message the person forwarded and has not asked about.
	forwarded   string
	forwardedAt time.Time
	// resetAt is when the person started a new topic: nothing older is
	// remembered, also from the log.
	resetAt  time.Time
	nextLink int
}

// talks keeps the conversations by person (users.id).
type talks struct {
	mu sync.Mutex
	of map[int64]*talk
}

// get returns the conversation of actor without what has expired. The
// caller holds the lock.
func (ts *talks) get(actor int64, now time.Time) *talk {
	if ts.of == nil {
		ts.of = map[int64]*talk{}
	}
	t := ts.of[actor]
	if t == nil {
		t = &talk{}
		ts.of[actor] = t
	}
	turns := t.turns[:0]
	for _, x := range t.turns {
		if now.Sub(x.at) < shortFor {
			turns = append(turns, x)
		}
	}
	t.turns = turns
	links := t.links[:0]
	for _, x := range t.links {
		if now.Sub(x.at) < linksFor {
			links = append(links, x)
		}
	}
	t.links = links
	if t.forwarded != "" && now.Sub(t.forwardedAt) >= forwardFor {
		t.forwarded = ""
	}
	return t
}

// addLinks remembers the links of actor, the newest first, and returns the
// id of the first of urls (0 when there are none).
func (ts *talks) addLinks(actor int64, urls []string, now time.Time) int {
	if len(urls) == 0 {
		return 0
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.get(actor, now)
	first := 0
	// The first of urls ends up the newest.
	for i := len(urls) - 1; i >= 0; i-- {
		u := urls[i]
		kept := t.links[:0]
		for _, x := range t.links {
			if x.url != u {
				kept = append(kept, x)
			}
		}
		t.nextLink++
		t.links = append([]talkLink{{id: t.nextLink, url: u, at: now}}, kept...)
		first = t.nextLink
	}
	if len(t.links) > linksKept {
		t.links = t.links[:linksKept]
	}
	return first
}

// links returns the links of actor, the newest first.
func (ts *talks) links(actor int64, now time.Time) []string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.get(actor, now)
	out := make([]string, len(t.links))
	for i, x := range t.links {
		out[i] = x.url
	}
	return out
}

// link returns the link of actor with the id.
func (ts *talks) link(actor int64, id int, now time.Time) (string, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, x := range ts.get(actor, now).links {
		if x.id == id {
			return x.url, true
		}
	}
	return "", false
}

// forward keeps a message actor forwarded until they ask about it.
func (ts *talks) forward(actor int64, text string, now time.Time) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.get(actor, now)
	t.forwarded, t.forwardedAt = cutText(text, maxQuotedRunes), now
}

// takeForwarded returns the forwarded message of actor and forgets it.
func (ts *talks) takeForwarded(actor int64, now time.Time) string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.get(actor, now)
	text := t.forwarded
	t.forwarded = ""
	return text
}

// remember adds a turn to the short memory of actor.
func (ts *talks) remember(actor int64, question, answer string, messageID int, now time.Time) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.get(actor, now)
	t.turns = append(t.turns, talkTurn{question: question, answer: answer, messageID: messageID, at: now})
	if len(t.turns) > shortTurns {
		t.turns = t.turns[len(t.turns)-shortTurns:]
	}
}

// history returns the short memory of actor, oldest first, and whether the
// message with the id is one of its answers.
func (ts *talks) history(actor int64, replyTo int, now time.Time) (turns []assistant.Turn, has bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, x := range ts.get(actor, now).turns {
		turns = append(turns, assistant.Turn{Question: x.question, Answer: x.answer})
		if replyTo != 0 && x.messageID == replyTo {
			has = true
		}
	}
	return turns, has
}

// since is the moment the memory of actor starts at: nothing before the
// last new topic.
func (ts *talks) since(actor int64, now time.Time) time.Time {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.get(actor, now).resetAt
}

// reset starts a new topic for actor: the turns, the links and the
// forwarded message are forgotten.
func (ts *talks) reset(actor int64, now time.Time) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.of == nil {
		ts.of = map[int64]*talk{}
	}
	next := 0
	if t := ts.of[actor]; t != nil {
		next = t.nextLink
	}
	ts.of[actor] = &talk{resetAt: now, nextLink: next}
}

// --- what a message brings -------------------------------------------------------

// messageContext reads what a message brings besides its text: its links,
// whether it was forwarded, and the message it replies to.
func messageContext(m *models.Message) (urls []string, forwarded bool, quoted *quotedMessage) {
	text, entities := m.Text, m.Entities
	if text == "" {
		text, entities = m.Caption, m.CaptionEntities
	}
	urls = messageURLs(text, entities)
	if lp := m.LinkPreviewOptions; lp != nil && lp.URL != nil {
		urls = appendLink(urls, *lp.URL)
	}
	forwarded = m.ForwardOrigin != nil
	r := m.ReplyToMessage
	if r == nil && m.Quote == nil && m.ExternalReply == nil {
		return urls, forwarded, nil
	}
	q := &quotedMessage{}
	if r != nil {
		q.id = r.ID
		q.own = r.From != nil && r.From.IsBot
		q.text, entities = r.Text, r.Entities
		if q.text == "" {
			q.text, entities = r.Caption, r.CaptionEntities
		}
		q.urls = messageURLs(q.text, entities)
		if lp := r.LinkPreviewOptions; lp != nil && lp.URL != nil {
			q.urls = appendLink(q.urls, *lp.URL)
		}
	}
	// The part of the message the person picked says what they mean.
	if m.Quote != nil && strings.TrimSpace(m.Quote.Text) != "" {
		q.text = m.Quote.Text
		for _, u := range messageURLs(m.Quote.Text, m.Quote.Entities) {
			q.urls = appendLink(q.urls, u)
		}
	}
	if e := m.ExternalReply; e != nil && e.LinkPreviewOptions != nil && e.LinkPreviewOptions.URL != nil {
		q.urls = appendLink(q.urls, *e.LinkPreviewOptions.URL)
	}
	q.text = cutText(strings.TrimSpace(q.text), maxQuotedRunes)
	if q.text == "" && len(q.urls) == 0 {
		return urls, forwarded, nil
	}
	return urls, forwarded, q
}

// cutText cuts s to n runes.
func cutText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n])) + "…"
	}
	return s
}

// urlInText finds the addresses written out in a text.
var urlInText = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"']+`)

// messageURLs returns the links of a text: the ones Telegram marked (an
// address in the text, a link under words), or without marks the ones
// written out with their scheme, in order, each once, in the form the
// reader takes.
func messageURLs(text string, entities []models.MessageEntity) []string {
	var out []string
	units := utf16.Encode([]rune(text))
	for _, e := range entities {
		switch e.Type {
		case models.MessageEntityTypeTextLink:
			out = appendLink(out, e.URL)
		case models.MessageEntityTypeURL:
			if e.Offset >= 0 && e.Length > 0 && e.Offset+e.Length <= len(units) {
				out = appendLink(out, string(utf16.Decode(units[e.Offset:e.Offset+e.Length])))
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	// No marks (a voice message put into words): the addresses written out.
	for _, m := range urlInText.FindAllString(text, -1) {
		out = appendLink(out, strings.TrimRight(m, ".,;:!?»”’)]}"))
	}
	return out
}

// appendLink adds a link to the list when it is one the reader may open
// and is not there yet.
func appendLink(list []string, raw string) []string {
	u, ok := normalLink(raw)
	if !ok {
		return list
	}
	for _, x := range list {
		if x == u {
			return list
		}
	}
	return append(list, u)
}

// normalLink puts an address in the form the reader takes: with a scheme
// (https when the person wrote none), without the punctuation of the
// sentence around it; false when it is not a public web address.
func normalLink(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, ".,;:!?»”’")
	if raw == "" {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := linkread.Check(raw)
	if err != nil {
		return "", false
	}
	u.Fragment = ""
	return u.String(), true
}

// onlyLink reports whether a message is a link and nothing else, and
// returns it.
func onlyLink(text string, urls []string) (string, bool) {
	text = strings.TrimSpace(text)
	if len(urls) != 1 || text == "" || strings.ContainsAny(text, " \t\n") {
		return "", false
	}
	if u, ok := normalLink(text); ok && u == urls[0] {
		return u, true
	}
	return "", false
}

// linkHost is the host of a link, for a message.
func linkHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	return strings.TrimPrefix(u.Hostname(), "www.")
}

// addressLike reports whether a word is an address written out with its
// scheme.
func addressLike(word string) bool {
	w := strings.ToLower(word)
	return strings.HasPrefix(w, "http://") || strings.HasPrefix(w, "https://")
}
