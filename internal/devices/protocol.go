// Package devices is the channel between the bot and the devices of the
// home (an ESP board, a Raspberry Pi) over MQTT, as docs/DEVICES.md
// describes it: a device registers with a manifest of its states, actions
// and notifications, the bot shows it, sends it signed commands and tells
// its notifications to the people of the home, and publishes the state of
// the home for the devices to read.
//
// protocol.go is the wire format: the topics, the signature and the
// messages; hub.go runs the channel.
package devices

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Version is the version of the protocol ("v" of every message).
const Version = 1

// The topics of the channel.
const (
	// TopicPrefix is the root of every topic.
	TopicPrefix = "homebot/"
	// TopicDevices is what the bot subscribes to: every device's topics.
	TopicDevices = "homebot/dev/+/+"
	// TopicHomeState is the state of the home the bot publishes.
	TopicHomeState = "homebot/home/state"
	// TopicBotStatus is online / offline of the bot (its last will).
	TopicBotStatus = "homebot/bot/status"
)

// The kinds of a device's topics (homebot/dev/<id>/<kind>).
const (
	KindManifest = "manifest"
	KindState    = "state"
	KindStatus   = "status"
	KindCmd      = "cmd"
	KindResult   = "result"
	KindNotify   = "notify"
	// KindPing is a device asking the bot how it sees it; the bot answers
	// on KindPong.
	KindPing = "ping"
	KindPong = "pong"
)

// ActionPing is the check the bot sends as a command: any answer means
// the device is alive. Ids of a manifest cannot start with "_", so it is
// never one of the device's own actions.
const ActionPing = "_ping"

// The payloads of the status topics.
const (
	StatusOnline  = "online"
	StatusOffline = "offline"
)

// Limits of the protocol.
const (
	MaxManifestBytes = 16 << 10
	MaxMessageBytes  = 4 << 10
	maxDefs          = 32
	maxValues        = 24
	maxTitle         = 64
	maxValue         = 32
	// MaxText is the longest text a device may send (a state, a result, a
	// notification, a text param).
	MaxText = 200
	// KeySize is the size of a device key in bytes.
	KeySize = 32
)

// The levels of a notification.
const (
	LevelInfo      = "info"
	LevelImportant = "important"
)

// The types of a state and of a param.
const (
	TypeNumber = "number"
	TypeBool   = "bool"
	TypeEnum   = "enum"
	TypeText   = "text"
)

var (
	idPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,30}[a-z0-9]$`)
	defPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,31}$`)
)

// ValidID reports whether id can be a device id: [a-z0-9-], 3 to 32
// characters, not starting or ending with "-".
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Topic returns the topic of kind of device id.
func Topic(id, kind string) string { return TopicPrefix + "dev/" + id + "/" + kind }

// ParseTopic splits "homebot/dev/<id>/<kind>".
func ParseTopic(topic string) (id, kind string, ok bool) {
	rest, ok := strings.CutPrefix(topic, TopicPrefix+"dev/")
	if !ok {
		return "", "", false
	}
	id, kind, ok = strings.Cut(rest, "/")
	if !ok || !ValidID(id) || kind == "" || strings.Contains(kind, "/") {
		return "", "", false
	}
	return id, kind, true
}

// NewKey returns a new random device key.
func NewKey() ([]byte, error) {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		return nil, fmt.Errorf("devices: make a key: %w", err)
	}
	return k, nil
}

// EncodeKey renders a key as the owner copies it (standard base64).
func EncodeKey(k []byte) string { return base64.StdEncoding.EncodeToString(k) }

// DecodeKey reads a key EncodeKey rendered.
func DecodeKey(s string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(k) != KeySize {
		return nil, errors.New("devices: not a device key")
	}
	return k, nil
}

// signature is HMAC-SHA256 with key over topic + "\n" + body, in hex.
func signature(key []byte, topic string, body []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(topic))
	m.Write([]byte{'\n'})
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Sign returns the payload of body on topic: "<signature>.<body>".
func Sign(key []byte, topic string, body []byte) []byte {
	sig := signature(key, topic, body)
	out := make([]byte, 0, len(sig)+1+len(body))
	out = append(out, sig...)
	out = append(out, '.')
	return append(out, body...)
}

// Open checks the signature of a payload on topic and returns its body.
func Open(key []byte, topic string, payload []byte) ([]byte, bool) {
	sig, body, ok := strings.Cut(string(payload), ".")
	if !ok || len(sig) != sha256.Size*2 {
		return nil, false
	}
	want := signature(key, topic, []byte(body))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(want)) {
		return nil, false
	}
	return []byte(body), true
}

// Texts are the translations of a name, a title and the values of an enum.
type Texts struct {
	Name   string            `json:"name,omitempty"`
	Title  string            `json:"title,omitempty"`
	Values map[string]string `json:"values,omitempty"`
}

// StateDef is a state of a device.
type StateDef struct {
	ID     string           `json:"id"`
	Title  string           `json:"title"`
	Type   string           `json:"type"`
	Values []string         `json:"values,omitempty"`
	Unit   string           `json:"unit,omitempty"`
	I18n   map[string]Texts `json:"i18n,omitempty"`
}

// Param is what an action asks for before it is sent.
type Param struct {
	ID     string           `json:"id"`
	Title  string           `json:"title,omitempty"`
	Type   string           `json:"type"`
	Values []string         `json:"values,omitempty"`
	Min    *float64         `json:"min,omitempty"`
	Max    *float64         `json:"max,omitempty"`
	Step   *float64         `json:"step,omitempty"`
	Unit   string           `json:"unit,omitempty"`
	MaxLen int              `json:"max_len,omitempty"`
	I18n   map[string]Texts `json:"i18n,omitempty"`
}

// ActionDef is an action of a device.
type ActionDef struct {
	ID      string           `json:"id"`
	Title   string           `json:"title"`
	Confirm bool             `json:"confirm,omitempty"`
	Params  []Param          `json:"params,omitempty"`
	I18n    map[string]Texts `json:"i18n,omitempty"`
}

// NotificationDef is a notification a device may send.
type NotificationDef struct {
	ID    string           `json:"id"`
	Title string           `json:"title"`
	Level string           `json:"level"`
	I18n  map[string]Texts `json:"i18n,omitempty"`
}

// Manifest is what a device is and can do.
type Manifest struct {
	V             int               `json:"v"`
	Name          string            `json:"name"`
	Model         string            `json:"model,omitempty"`
	FW            string            `json:"fw,omitempty"`
	I18n          map[string]Texts  `json:"i18n,omitempty"`
	States        []StateDef        `json:"states,omitempty"`
	Actions       []ActionDef       `json:"actions,omitempty"`
	Notifications []NotificationDef `json:"notifications,omitempty"`
}

// ErrManifest is a manifest the bot does not take.
var ErrManifest = errors.New("devices: bad manifest")

func badManifest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrManifest, fmt.Sprintf(format, args...))
}

// ParseManifest reads and checks a manifest.
func ParseManifest(body []byte) (*Manifest, error) {
	if len(body) > MaxManifestBytes {
		return nil, badManifest("%d bytes, at most %d", len(body), MaxManifestBytes)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, badManifest("%v", err)
	}
	if err := m.check(); err != nil {
		return nil, err
	}
	return &m, nil
}

func checkTitle(what, s string) error {
	if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > maxTitle {
		return badManifest("%s: a title of 1 to %d characters", what, maxTitle)
	}
	return nil
}

func checkIDs[T any](what string, defs []T, id func(T) string) error {
	if len(defs) > maxDefs {
		return badManifest("%d %s, at most %d", len(defs), what, maxDefs)
	}
	seen := map[string]bool{}
	for _, d := range defs {
		i := id(d)
		if !defPattern.MatchString(i) {
			return badManifest("%s id %q: [a-z0-9_], up to 32, not starting with _", what, i)
		}
		if seen[i] {
			return badManifest("%s id %q twice", what, i)
		}
		seen[i] = true
	}
	return nil
}

func checkValues(what string, values []string) error {
	if len(values) == 0 || len(values) > maxValues {
		return badManifest("%s: 1 to %d values", what, maxValues)
	}
	seen := map[string]bool{}
	for _, v := range values {
		if v == "" || utf8.RuneCountInString(v) > maxValue || seen[v] {
			return badManifest("%s: value %q", what, v)
		}
		seen[v] = true
	}
	return nil
}

// checkTexts checks the translations of a definition: names and titles
// as long as titles may be, values as long as values may be.
func checkTexts(what string, texts map[string]Texts) error {
	for lang, t := range texts {
		for _, s := range []string{t.Name, t.Title} {
			if utf8.RuneCountInString(s) > maxTitle {
				return badManifest("%s: the %s translation longer than %d characters", what, lang, maxTitle)
			}
		}
		for _, v := range t.Values {
			if utf8.RuneCountInString(v) > maxValue {
				return badManifest("%s: the %s translation of a value longer than %d characters", what, lang, maxValue)
			}
		}
	}
	return nil
}

func (m *Manifest) check() error {
	if m.V != Version {
		return badManifest("version %d, the bot speaks %d", m.V, Version)
	}
	if err := checkTitle("name", m.Name); err != nil {
		return err
	}
	if err := checkTexts("name", m.I18n); err != nil {
		return err
	}
	if err := checkIDs("states", m.States, func(d StateDef) string { return d.ID }); err != nil {
		return err
	}
	if err := checkIDs("actions", m.Actions, func(d ActionDef) string { return d.ID }); err != nil {
		return err
	}
	if err := checkIDs("notifications", m.Notifications, func(d NotificationDef) string { return d.ID }); err != nil {
		return err
	}
	for _, s := range m.States {
		if err := checkTitle("state "+s.ID, s.Title); err != nil {
			return err
		}
		if err := checkTexts("state "+s.ID, s.I18n); err != nil {
			return err
		}
		switch s.Type {
		case TypeNumber, TypeBool, TypeText:
		case TypeEnum:
			if err := checkValues("state "+s.ID, s.Values); err != nil {
				return err
			}
		default:
			return badManifest("state %s: type %q", s.ID, s.Type)
		}
	}
	for i := range m.Actions {
		a := &m.Actions[i]
		if err := checkTitle("action "+a.ID, a.Title); err != nil {
			return err
		}
		if err := checkTexts("action "+a.ID, a.I18n); err != nil {
			return err
		}
		if err := checkIDs("params of "+a.ID, a.Params, func(p Param) string { return p.ID }); err != nil {
			return err
		}
		if len(a.Params) > 4 {
			return badManifest("action %s: at most 4 params", a.ID)
		}
		for j := range a.Params {
			if err := a.Params[j].check(a.ID); err != nil {
				return err
			}
		}
	}
	for _, n := range m.Notifications {
		if err := checkTitle("notification "+n.ID, n.Title); err != nil {
			return err
		}
		if err := checkTexts("notification "+n.ID, n.I18n); err != nil {
			return err
		}
		if n.Level != LevelInfo && n.Level != LevelImportant {
			return badManifest("notification %s: level %q", n.ID, n.Level)
		}
	}
	return nil
}

func (p *Param) check(action string) error {
	what := "param " + action + "." + p.ID
	if p.Title != "" {
		if err := checkTitle(what, p.Title); err != nil {
			return err
		}
	}
	if err := checkTexts(what, p.I18n); err != nil {
		return err
	}
	switch p.Type {
	case TypeBool:
	case TypeEnum:
		return checkValues(what, p.Values)
	case TypeNumber:
		if p.Min == nil || p.Max == nil || p.Step == nil || *p.Min >= *p.Max || *p.Step <= 0 ||
			math.IsInf(*p.Min, 0) || math.IsInf(*p.Max, 0) || math.IsNaN(*p.Step) {
			return badManifest("%s: min < max and step > 0 are required", what)
		}
	case TypeText:
		if p.MaxLen < 0 || p.MaxLen > MaxText {
			return badManifest("%s: max_len up to %d", what, MaxText)
		}
		if p.MaxLen == 0 {
			p.MaxLen = MaxText
		}
	default:
		return badManifest("%s: type %q", what, p.Type)
	}
	return nil
}

// tr returns the translation of lang of a text, or the English one.
func tr(i18n map[string]Texts, lang domain.Language, pick func(Texts) string, english string) string {
	if t, ok := i18n[string(lang)]; ok {
		if s := strings.TrimSpace(pick(t)); s != "" {
			return s
		}
	}
	return english
}

func title(t Texts) string { return t.Title }

// NameIn returns the name of the device in lang.
func (m *Manifest) NameIn(lang domain.Language) string {
	return tr(m.I18n, lang, func(t Texts) string { return t.Name }, m.Name)
}

// TitleIn returns the title of the state in lang.
func (d *StateDef) TitleIn(lang domain.Language) string { return tr(d.I18n, lang, title, d.Title) }

// ValueIn returns how a value of the enum state reads in lang.
func (d *StateDef) ValueIn(lang domain.Language, v string) string {
	return valueIn(d.I18n, lang, v)
}

// TitleIn returns the title of the action in lang.
func (a *ActionDef) TitleIn(lang domain.Language) string { return tr(a.I18n, lang, title, a.Title) }

// TitleIn returns the title of the param in lang (its id without one).
func (p *Param) TitleIn(lang domain.Language) string {
	english := p.Title
	if english == "" {
		english = p.ID
	}
	return tr(p.I18n, lang, title, english)
}

// ValueIn returns how a value of the enum param reads in lang.
func (p *Param) ValueIn(lang domain.Language, v string) string { return valueIn(p.I18n, lang, v) }

// TitleIn returns the title of the notification in lang.
func (n *NotificationDef) TitleIn(lang domain.Language) string {
	return tr(n.I18n, lang, title, n.Title)
}

func valueIn(i18n map[string]Texts, lang domain.Language, v string) string {
	if t, ok := i18n[string(lang)]; ok {
		if s := strings.TrimSpace(t.Values[v]); s != "" {
			return s
		}
	}
	return v
}

// Action returns the action id of the manifest.
func (m *Manifest) Action(id string) (*ActionDef, bool) {
	for i := range m.Actions {
		if m.Actions[i].ID == id {
			return &m.Actions[i], true
		}
	}
	return nil, false
}

// Notification returns the notification id of the manifest.
func (m *Manifest) Notification(id string) (*NotificationDef, bool) {
	for i := range m.Notifications {
		if m.Notifications[i].ID == id {
			return &m.Notifications[i], true
		}
	}
	return nil, false
}

// ErrParam is a param value an action does not take.
var ErrParam = errors.New("devices: bad param")

// Value checks and converts one value of the param: a bool, a string of
// the enum, a number within its range on its step, a text up to its
// length.
func (p *Param) Value(v any) (any, error) {
	switch p.Type {
	case TypeBool:
		if b, ok := v.(bool); ok {
			return b, nil
		}
	case TypeEnum:
		if s, ok := v.(string); ok {
			for _, x := range p.Values {
				if x == s {
					return s, nil
				}
			}
		}
	case TypeNumber:
		f, ok := v.(float64)
		if !ok {
			if i, isInt := v.(int); isInt {
				f, ok = float64(i), true
			}
		}
		if ok && !math.IsNaN(f) && f >= *p.Min-1e-9 && f <= *p.Max+1e-9 {
			steps := (f - *p.Min) / *p.Step
			if math.Abs(steps-math.Round(steps)) < 1e-6 {
				return f, nil
			}
		}
	case TypeText:
		if s, ok := v.(string); ok {
			s = Clean(s, p.MaxLen)
			if s != "" {
				return s, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrParam, p.ID)
}

// CheckParams checks the values of every param of the action.
func (a *ActionDef) CheckParams(values map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(a.Params))
	for i := range a.Params {
		p := &a.Params[i]
		raw, ok := values[p.ID]
		if !ok {
			return nil, fmt.Errorf("%w: %s missing", ErrParam, p.ID)
		}
		v, err := p.Value(raw)
		if err != nil {
			return nil, err
		}
		out[p.ID] = v
	}
	if len(values) != len(a.Params) {
		return nil, fmt.Errorf("%w: unknown params", ErrParam)
	}
	return out, nil
}

// Clean makes text from a device safe to show: no control characters,
// spaces folded, at most max characters.
func Clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return ' '
		case unicode.IsControl(r) || r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if max < 2 {
		max = 2
	}
	if utf8.RuneCountInString(s) > max {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return s
}

// Command is what the bot sends to a device.
type Command struct {
	V      int            `json:"v"`
	Req    string         `json:"req"`
	Action string         `json:"action"`
	Params map[string]any `json:"params"`
	TS     int64          `json:"ts"`
	Exp    int64          `json:"exp"`
	By     string         `json:"by"`
}

// Result is a device's answer to a command.
type Result struct {
	V    int    `json:"v"`
	Req  string `json:"req"`
	OK   bool   `json:"ok"`
	Text string `json:"text,omitempty"`
}

// Ping is a device asking the bot how it sees it (KindPing).
type Ping struct {
	V   int    `json:"v"`
	Req string `json:"req"`
}

// Pong is the bot's answer to a Ping (KindPong): the device as the bot
// sees it.
type Pong struct {
	V   int    `json:"v"`
	Req string `json:"req"`
	// TS is the bot's time (unix seconds): a device without a clock of its
	// own may take it.
	TS int64 `json:"ts"`
	// Registered: the bot has a manifest of the device it took.
	Registered bool `json:"registered"`
	// Online is the status the bot has of it.
	Online bool `json:"online"`
	// StateAt is when the bot last took its state (unix seconds; 0: never).
	StateAt int64 `json:"state_at,omitempty"`
	// Problem is the last message of the device the bot refused within the
	// hour, and why ("manifest: ..."), so the device can tell it in its log.
	Problem string `json:"problem,omitempty"`
}

// Notification is a notification of a device.
type Notification struct {
	V    int    `json:"v"`
	ID   string `json:"id"`
	Text string `json:"text,omitempty"`
}

// HomeWeather is the weather of one day for the devices.
type HomeWeather struct {
	MinC             int     `json:"min_c"`
	MaxC             int     `json:"max_c"`
	Code             int     `json:"code"`
	PrecipitationPct int     `json:"precipitation_pct"`
	WindMS           float64 `json:"wind_ms"`
}

// HomeInverter is one inverter in the state of the home.
type HomeInverter struct {
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	Grid       bool   `json:"grid"`
	BatterySOC int    `json:"battery_soc"`
	BatteryW   int    `json:"battery_w"`
	LoadW      int    `json:"load_w"`
	PVW        int    `json:"pv_w"`
}

// HomeState is what the bot publishes on TopicHomeState: at the top the
// inverters that answer taken together (the grid is off when any lost it,
// the lowest battery charge, the sums of the powers), each of them in
// Inverters, and the weather of today and tomorrow when the home has a
// city.
type HomeState struct {
	V          int                     `json:"v"`
	TS         int64                   `json:"ts"`
	Grid       *bool                   `json:"grid,omitempty"`
	BatterySOC *int                    `json:"battery_soc,omitempty"`
	BatteryW   *int                    `json:"battery_w,omitempty"`
	LoadW      *int                    `json:"load_w,omitempty"`
	PVW        *int                    `json:"pv_w,omitempty"`
	Inverters  []HomeInverter          `json:"inverters,omitempty"`
	Weather    map[string]*HomeWeather `json:"weather,omitempty"`
}
