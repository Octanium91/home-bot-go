//go:build loadtest

// Package faketg is the stand-in for the Telegram Bot API of the load test
// (docs/LOADTEST.md, 5.1), built from e2e/faketg: plain HTTP on a loopback
// address, the bot pointed at it with HOMEBOT_TELEGRAM_API. It serves
// getUpdates (long polling over the updates the people of the scenario
// queue), getMe, sendMessage, editMessage*, answerCallbackQuery,
// deleteMessage and getFile, and answers every other method with true. The
// Date header is the real time (the schedules of the bot need it).
//
// On top of the e2e stand-in it has Telegram's limits (strict: answered
// with 429 and 400; lenient: only counted), a delay per call, outages
// (connections refused) and counters. The harness drives it through its
// Go methods: the people's messages and button presses, the log of what
// the bot did.
package faketg

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limits of the strict mode (5.1, decision 12.4).
const (
	GlobalPerSecond = 30
	ChatPerSecond   = 1
	ChatBurst       = 3
	MaxText         = 4096
	MaxButtons      = 100
	maxPoll         = 25 * time.Second
	// keptText bounds the text kept in the log of a call.
	keptText = 16 << 10
)

// Mode is how the limits apply.
type Mode string

const (
	Lenient Mode = "lenient"
	Strict  Mode = "strict"
)

// Entry is one call of the bot (getUpdates is not logged).
type Entry struct {
	Seq       int             `json:"seq"`
	At        time.Time       `json:"at"`
	Method    string          `json:"method"`
	ChatID    int64           `json:"chat_id,omitempty"`
	MessageID int             `json:"message_id,omitempty"`
	Text      string          `json:"text,omitempty"`
	Markup    json.RawMessage `json:"reply_markup,omitempty"`
	// Status is the HTTP status answered: 200, 429 or 400.
	Status int `json:"status"`
	// Over tells which limit the call broke, also in lenient mode:
	// "global", "chat", "text", "keyboard" or "".
	Over    string `json:"over,omitempty"`
	Buttons int    `json:"buttons,omitempty"`
	TextLen int    `json:"text_len,omitempty"`
}

// Button is one inline button of an Entry.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// Buttons returns the inline buttons of the entry, row by row flattened.
func (e Entry) ButtonList() []Button {
	if len(e.Markup) == 0 {
		return nil
	}
	var m struct {
		Inline [][]Button `json:"inline_keyboard"`
	}
	if json.Unmarshal(e.Markup, &m) != nil {
		return nil
	}
	var out []Button
	for _, r := range m.Inline {
		out = append(out, r...)
	}
	return out
}

// Find returns the first button whose callback data has prefix.
func (e Entry) Find(prefix string) (Button, bool) {
	for _, b := range e.ButtonList() {
		if strings.HasPrefix(b.Data, prefix) {
			return b, true
		}
	}
	return Button{}, false
}

// Counters are the totals of 8.1.
type Counters struct {
	Calls        map[string]int64 `json:"calls"`
	ByChat       map[int64]int64  `json:"by_chat"`
	TooMany      int64            `json:"answered_429"`
	BadRequest   int64            `json:"answered_400"`
	OverGlobal   int64            `json:"over_global"`
	OverChat     int64            `json:"over_chat"`
	OverText     int64            `json:"over_text"`
	OverKeyboard int64            `json:"over_keyboard"`
	MaxText      int              `json:"max_text"`
	MaxButtons   int              `json:"max_buttons"`
	Refused      int64            `json:"refused_during_outage"`
}

type bucket struct {
	tokens float64
	at     time.Time
}

func (b *bucket) take(now time.Time, rate, burst float64) bool {
	if b.at.IsZero() {
		b.tokens, b.at = burst, now
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// Server is the stand-in.
type Server struct {
	addr  string
	delay time.Duration

	mu      sync.Mutex
	mode    Mode
	updates []map[string]any
	wake    chan struct{}
	nextUpd int64
	nextMsg int
	log     []Entry
	c       Counters
	global  bucket
	chats   map[int64]*bucket
	ln      net.Listener
	srv     *http.Server
	outage  bool
	closed  bool
	// polling is when the last getUpdates came in.
	polledAt time.Time
	// callbacks is the chat of each callback query pressed, so that its
	// answerCallbackQuery is logged with the chat.
	callbacks map[string]int64
}

// New starts the stand-in on addr (loopback) with a delay per call.
func New(addr string, delay time.Duration) (*Server, error) {
	s := &Server{addr: addr, delay: delay, mode: Lenient, wake: make(chan struct{}), nextUpd: 1000, nextMsg: 100,
		chats: map[int64]*bucket{}, callbacks: map[string]int64{}, c: Counters{Calls: map[string]int64{}, ByChat: map[int64]int64{}}}
	s.srv = &http.Server{Handler: http.HandlerFunc(s.api), ReadHeaderTimeout: 10 * time.Second}
	if err := s.listen(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) listen() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.addr = ln.Addr().String()
	s.mu.Unlock()
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

// URL is the address to give the bot.
func (s *Server) URL() string { return "http://" + s.addr }

// SetMode switches the limits.
func (s *Server) SetMode(m Mode) {
	s.mu.Lock()
	s.mode = m
	s.mu.Unlock()
}

// SetOutage refuses connections (true) or takes them again.
func (s *Server) SetOutage(on bool) error {
	s.mu.Lock()
	if s.outage == on {
		s.mu.Unlock()
		return nil
	}
	s.outage = on
	ln := s.ln
	s.mu.Unlock()
	if on {
		// Close the listener and every connection, the long polls too.
		// Either close may find the listener closed by the other.
		srv := s.srv
		s.srv = &http.Server{Handler: http.HandlerFunc(s.api), ReadHeaderTimeout: 10 * time.Second}
		_ = srv.Close()
		_ = ln.Close()
		return nil
	}
	var err error
	for i := 0; i < 40; i++ {
		if err = s.listen(); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

// Close stops it.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.srv.Close()
}

// PolledAt is when the bot last asked for updates.
func (s *Server) PolledAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polledAt
}

// Counters returns a copy of the counters.
func (s *Server) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.c
	c.Calls = map[string]int64{}
	for k, v := range s.c.Calls {
		c.Calls[k] = v
	}
	c.ByChat = map[int64]int64{}
	for k, v := range s.c.ByChat {
		c.ByChat[k] = v
	}
	return c
}

// Log returns the entries after seq.
func (s *Server) Log(since int) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if since < 0 {
		since = 0
	}
	if since >= len(s.log) {
		return nil
	}
	return append([]Entry(nil), s.log[since:]...)
}

// Seq is the number of the last entry.
func (s *Server) Seq() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.log)
}

// Pending is the number of updates the bot has not taken yet.
func (s *Server) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updates)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func reply(w http.ResponseWriter, result any) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func chat(id int64) map[string]any {
	return map[string]any{"id": id, "type": "private", "first_name": "Person " + strconv.FormatInt(id, 10)}
}

func user(id int64, lang string) map[string]any {
	if lang == "" {
		lang = "en"
	}
	return map[string]any{"id": id, "is_bot": false, "first_name": "Person " + strconv.FormatInt(id, 10), "language_code": lang}
}

func message(id int, chatID int64, text string) map[string]any {
	return map[string]any{"message_id": id, "date": time.Now().Unix(), "text": text, "chat": chat(chatID)}
}

// sending are the methods that count against the message limits.
var sending = map[string]bool{
	"sendMessage": true, "editMessageText": true, "editMessageReplyMarkup": true, "editMessageCaption": true,
	"sendDocument": true, "sendPhoto": true, "copyMessage": true, "forwardMessage": true,
}

func countButtons(markup string) int {
	var m struct {
		Inline [][]json.RawMessage `json:"inline_keyboard"`
	}
	if json.Unmarshal([]byte(markup), &m) != nil {
		return 0
	}
	n := 0
	for _, r := range m.Inline {
		n += len(r)
	}
	return n
}

// api serves /bot<token>/<method>.
func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(path, "file/") {
		http.NotFound(w, r)
		return
	}
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "bot") {
		http.NotFound(w, r)
		return
	}
	method := parts[1]
	if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		_ = r.ParseForm()
	}
	if method == "getUpdates" {
		s.getUpdates(w, r)
		return
	}
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	field := r.FormValue
	chatID, _ := strconv.ParseInt(field("chat_id"), 10, 64)
	msgID, _ := strconv.Atoi(field("message_id"))
	text := field("text")
	if text == "" {
		text = field("caption")
	}
	markup := field("reply_markup")
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	if method == "answerCallbackQuery" && chatID == 0 {
		// Not counted against the chat's limits (sending), only logged
		// with it.
		chatID = s.callbacks[field("callback_query_id")]
	}
	e := Entry{At: now, Method: method, ChatID: chatID, MessageID: msgID, Status: http.StatusOK,
		TextLen: len([]rune(text)), Buttons: countButtons(markup)}
	if len(text) > keptText {
		e.Text = text[:keptText]
	} else {
		e.Text = text
	}
	if markup != "" {
		e.Markup = json.RawMessage(markup)
	}
	s.c.Calls[method]++
	if chatID != 0 {
		s.c.ByChat[chatID]++
	}
	s.c.MaxText = max(s.c.MaxText, e.TextLen)
	s.c.MaxButtons = max(s.c.MaxButtons, e.Buttons)
	if sending[method] {
		switch {
		case e.TextLen > MaxText:
			e.Over = "text"
			s.c.OverText++
		case e.Buttons > MaxButtons:
			e.Over = "keyboard"
			s.c.OverKeyboard++
		case !s.global.take(now, GlobalPerSecond, GlobalPerSecond):
			e.Over = "global"
			s.c.OverGlobal++
		default:
			b := s.chats[chatID]
			if b == nil {
				b = &bucket{}
				s.chats[chatID] = b
			}
			if !b.take(now, ChatPerSecond, ChatBurst) {
				e.Over = "chat"
				s.c.OverChat++
			}
		}
	}
	e.Seq = len(s.log) + 1
	if e.Over != "" && s.mode == Strict {
		switch e.Over {
		case "text", "keyboard":
			e.Status = http.StatusBadRequest
			s.c.BadRequest++
			desc := "Bad Request: message is too long"
			if e.Over == "keyboard" {
				desc = "Bad Request: reply markup is too long"
			}
			s.log = append(s.log, e)
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error_code": 400, "description": desc})
		default:
			e.Status = http.StatusTooManyRequests
			s.c.TooMany++
			s.log = append(s.log, e)
			retry := 1
			if e.Over == "global" {
				retry = 1
			}
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error_code": 429,
				"description": fmt.Sprintf("Too Many Requests: retry after %d", retry), "parameters": map[string]any{"retry_after": retry}})
		}
		return
	}
	switch method {
	case "getMe":
		reply(w, map[string]any{"id": 999, "is_bot": true, "first_name": "Load test home bot", "username": "load_home_bot"})
		return
	case "sendMessage", "sendDocument", "sendPhoto":
		s.nextMsg++
		e.MessageID = s.nextMsg
		reply(w, message(s.nextMsg, chatID, text))
	case "editMessageText", "editMessageReplyMarkup", "editMessageCaption":
		reply(w, message(msgID, chatID, text))
	case "getFile":
		reply(w, map[string]any{"file_id": field("file_id"), "file_unique_id": "u", "file_size": 0, "file_path": "documents/none"})
	default:
		reply(w, true)
	}
	s.log = append(s.log, e)
}

// getUpdates answers with the queued updates from offset on, waiting up to
// the timeout asked (maxPoll at most) for one.
func (s *Server) getUpdates(w http.ResponseWriter, r *http.Request) {
	offset, _ := strconv.ParseInt(r.FormValue("offset"), 10, 64)
	timeout, _ := strconv.Atoi(r.FormValue("timeout"))
	wait := min(time.Duration(timeout)*time.Second, maxPoll)
	deadline := time.After(wait)
	for {
		s.mu.Lock()
		s.polledAt = time.Now()
		s.c.Calls["getUpdates"]++
		kept := s.updates[:0]
		for _, u := range s.updates {
			if u["update_id"].(int64) >= offset {
				kept = append(kept, u)
			}
		}
		s.updates = kept
		if len(s.updates) > 0 {
			n := min(len(s.updates), 100)
			out := append([]map[string]any(nil), s.updates[:n]...)
			s.mu.Unlock()
			reply(w, out)
			return
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-deadline:
			reply(w, []any{})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// queue adds an update; the caller holds s.mu.
func (s *Server) queue(u map[string]any) int64 {
	s.nextUpd++
	u["update_id"] = s.nextUpd
	s.updates = append(s.updates, u)
	close(s.wake)
	s.wake = make(chan struct{})
	return s.nextUpd
}

// Send queues a message of person from (a private chat with the bot) and
// returns its message id.
func (s *Server) Send(from int64, text, lang string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextMsg++
	id := s.nextMsg
	m := message(id, from, text)
	m["from"] = user(from, lang)
	if strings.HasPrefix(text, "/") {
		n := len(strings.Fields(text)[0])
		m["entities"] = []any{map[string]any{"type": "bot_command", "offset": 0, "length": n}}
	}
	s.queue(map[string]any{"message": m})
	return id
}

// Press queues a press of the button data on message messageID.
func (s *Server) Press(from int64, messageID int, data, lang string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := fmt.Sprintf("cb%d", s.nextUpd+1)
	s.callbacks[id] = from
	s.queue(map[string]any{"callback_query": map[string]any{
		"id": id, "data": data, "chat_instance": "load",
		"from": user(from, lang), "message": message(messageID, from, ""),
	}})
}
