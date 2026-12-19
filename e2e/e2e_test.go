//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the zone of the home on any host
)

const (
	project  = "homebot-e2e"
	owner    = 1001
	stranger = 2002
	// The home's zone, which dates the months of the bills.
	homeZone = "Europe/Kyiv"
)

// entry is one call of the bot to Telegram (faketg's log).
type entry struct {
	Seq       int               `json:"seq"`
	Method    string            `json:"method"`
	ChatID    int64             `json:"chat_id"`
	MessageID int               `json:"message_id"`
	Text      string            `json:"text"`
	Markup    json.RawMessage   `json:"reply_markup"`
	Fields    map[string]string `json:"fields"`
}

// buttons lists the callback data of the inline keyboard.
func (e entry) buttons() []string {
	var kb struct {
		Rows [][]struct {
			Data string `json:"callback_data"`
		} `json:"inline_keyboard"`
	}
	_ = json.Unmarshal(e.Markup, &kb)
	var out []string
	for _, row := range kb.Rows {
		for _, b := range row {
			out = append(out, b.Data)
		}
	}
	return out
}

// button returns the first callback data starting with prefix.
func (e entry) button(t *testing.T, prefix string) string {
	t.Helper()
	for _, d := range e.buttons() {
		if strings.HasPrefix(d, prefix) {
			return d
		}
	}
	t.Fatalf("no %q button in %q: %v", prefix, e.Text, e.buttons())
	return ""
}

// stack is the compose project under test, faketg's control API and the
// web panel of the bot.
type stack struct {
	t       *testing.T
	root    string
	env     []string
	control string
	web     string
	seen    int // the last entry of the log looked at
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// up starts the stack from scratch (no volumes left from before) and takes
// it down with its volumes and images when the test ends.
func up(t *testing.T) *stack {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	port := getenv("E2E_CONTROL_PORT", "18080")
	webPort := getenv("E2E_WEB_PORT", "18081")
	s := &stack{t: t, root: root, control: "http://127.0.0.1:" + port, web: "http://127.0.0.1:" + webPort, env: append(os.Environ(),
		// No token in the environment: the web panel takes it.
		"TELEGRAM_BOT_TOKEN=",
		"HOMEBOT_WEB_PORT="+webPort,
		"E2E_CONTROL_PORT="+port,
		"POSTGRES_HOST_PORT="+getenv("E2E_DB_PORT", "55433"),
		"POSTGRES_USER=homebot", "POSTGRES_PASSWORD=homebot", "POSTGRES_DB=homebot",
	)}
	s.composeMay("down", "-v", "--remove-orphans")
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := s.composeMay("logs", "--no-color", "--tail", "60", "bot")
			t.Logf("bot logs:\n%s", out)
		}
		if os.Getenv("E2E_KEEP") != "" {
			t.Logf("E2E_KEEP: the stack %s is left running", project)
			return
		}
		s.composeMay("down", "-v", "--remove-orphans", "--rmi", "local")
	})
	s.compose("up", "-d", "--build")
	deadline := time.Now().Add(time.Minute)
	for {
		if _, _, err := s.fetch(); err == nil {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal("faketg does not answer")
		}
		time.Sleep(time.Second)
	}
}

func (s *stack) composeMay(args ...string) (string, error) {
	cmd := exec.Command("docker", append([]string{"compose", "-p", project,
		"-f", "docker-compose.yml", "-f", "e2e/docker-compose.e2e.yml"}, args...)...)
	cmd.Dir, cmd.Env = s.root, s.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *stack) compose(args ...string) {
	s.t.Helper()
	if out, err := s.composeMay(args...); err != nil {
		s.t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func (s *stack) post(path string, body any) []byte {
	s.t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(s.control+path, "application/json", bytes.NewReader(data))
	if err != nil {
		s.t.Fatalf("faketg %s: %v", path, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return buf.Bytes()
}

// fetch returns the whole log of the bot's calls and how many updates wait.
func (s *stack) fetch() ([]entry, int, error) {
	resp, err := http.Get(s.control + "/log?since=0")
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Entries []entry `json:"entries"`
		Pending int     `json:"pending_updates"`
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Entries, out.Pending, err
}

func (s *stack) all() []entry {
	s.t.Helper()
	entries, _, err := s.fetch()
	if err != nil {
		s.t.Fatal(err)
	}
	return entries
}

// expect waits for the next call of the bot whose text (a message, an edit,
// the toast of an answer) contains substr, and returns it.
func (s *stack) expect(substr string, within time.Duration) entry {
	s.t.Helper()
	deadline := time.Now().Add(within)
	for {
		for _, e := range s.all() {
			if e.Seq > s.seen && strings.Contains(e.Text, substr) {
				s.seen = e.Seq
				return e
			}
		}
		if time.Now().After(deadline) {
			var recent []string
			for _, e := range s.all() {
				if e.Seq > s.seen-5 && e.Text != "" {
					recent = append(recent, fmt.Sprintf("#%d %s %q", e.Seq, e.Method, e.Text))
				}
			}
			s.t.Fatalf("no %q within %s; lately:\n%s", substr, within, strings.Join(recent, "\n"))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// expectButton waits for the next message offering the button data.
func (s *stack) expectButton(data string, within time.Duration) entry {
	s.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, e := range s.all() {
			if e.Seq > s.seen && strings.Contains(string(e.Markup), `"`+data+`"`) {
				s.seen = e.Seq
				return e
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	s.t.Fatalf("no message with the button %q within %s", data, within)
	return entry{}
}

// webGet asks the web panel for path: the status code and the body (0 when
// the panel does not answer).
func (s *stack) webGet(path string) (int, string) {
	resp, err := http.Get(s.web + path)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// webStatus waits for the web panel to report phase and returns the status.
func (s *stack) webStatus(phase string, within time.Duration) map[string]any {
	s.t.Helper()
	deadline := time.Now().Add(within)
	var last string
	for time.Now().Before(deadline) {
		code, body := s.webGet("/api/status")
		var st map[string]any
		if code == http.StatusOK && json.Unmarshal([]byte(body), &st) == nil && st["phase"] == phase {
			return st
		}
		last = body
		time.Sleep(time.Second)
	}
	s.t.Fatalf("the web panel is not at %q within %s; last: %s", phase, within, last)
	return nil
}

// count is how many calls of the bot so far contain substr.
func (s *stack) count(substr string) int {
	n := 0
	for _, e := range s.all() {
		if strings.Contains(e.Text, substr) {
			n++
		}
	}
	return n
}

// person writes to the bot.
type person struct {
	s    *stack
	id   int64
	lang string
}

func (s *stack) person(id int64) person { return person{s: s, id: id, lang: "en"} }

// send writes text and returns the id of the message.
func (p person) send(text string) int {
	var out struct {
		ID int `json:"message_id"`
	}
	_ = json.Unmarshal(p.s.post("/send", map[string]any{"from": p.id, "text": text, "lang": p.lang}), &out)
	return out.ID
}

func (p person) press(messageID int, data string) {
	p.s.post("/press", map[string]any{"from": p.id, "message_id": messageID, "data": data, "lang": p.lang})
}

// period is a month of the home ("2026-09", "September 2026").
type period struct{ time.Time }

func (p period) key() string  { return p.Format("2006-01") }
func (p period) name() string { return p.Format("January 2006") }
func (p period) prev() period { return period{p.AddDate(0, -1, 0)} }

// month is the month as the bot names it in a line: the year only when it
// is not the one of now.
func (p period) month(now time.Time) string {
	if p.Year() == now.Year() {
		return p.Format("January")
	}
	return p.name()
}

// TestFromScratch runs the bot as it is deployed, from an empty database
// and settings volume to a home in use, and through the failures it must
// survive.
func TestFromScratch(t *testing.T) {
	s := up(t)
	me := s.person(owner)
	const wait = 45 * time.Second

	// Step 0: the database of docker compose is taken by itself; the web
	// panel asks for the Telegram token, takes it once (even by a GET) and
	// keeps it in the database, sealed.
	st := s.webStatus("token", 2*time.Minute)
	if st["database"] != "ok" {
		t.Errorf("status at the token step = %v", st)
	}
	if code, page := s.webGet("/?lang=en"); code != http.StatusOK || !strings.Contains(page, "Step 2 of 2") {
		t.Errorf("token page = %d\n%s", code, page)
	}
	if code, body := s.webGet("/api/token?token=nonsense"); code != http.StatusBadRequest {
		t.Errorf("a bad token = %d %s", code, body)
	}
	const token = "123456:e2e-fake-token"
	if code, body := s.webGet("/api/token?token=" + token); code != http.StatusOK || !strings.Contains(body, "test_home_bot") {
		t.Fatalf("the token = %d %s", code, body)
	}
	if code, body := s.webGet("/api/token?token=654321:e2e-other-token"); code != http.StatusConflict {
		t.Errorf("a second token = %d %s", code, body)
	}
	st = s.webStatus("running", 2*time.Minute)
	if st["telegram"] != "online" || st["database"] != "ok" {
		t.Errorf("status of the running bot = %v", st)
	}
	stored, err := s.composeMay("exec", "-T", "db", "psql", "-U", "homebot", "-d", "homebot", "-At",
		"-c", "SELECT value FROM bot_secrets WHERE name = 'telegram_token'")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(stored), "enc1:") || strings.Contains(stored, "e2e-fake-token") {
		t.Errorf("the token in the database = %q, %v", stored, err)
	}

	// The wizard: an own home; an inverter looked for and not found.
	me.send("/start")
	lang := s.expect("Step 1 of 4 · Language", wait)
	me.press(lang.MessageID, "onb:lang:en")
	cur := s.expect("In which currency do you pay for the home and the utilities", wait)
	me.press(cur.MessageID, "onb:cur:UAH")
	rent := s.expect("Do you rent this home", wait)
	me.press(rent.MessageID, "onb:rent:no")
	meters := s.expect("Which readings do you submit", wait)
	me.press(meters.MessageID, "onb:mtr:done")
	day := s.expect("On which day of the month do you submit the readings", wait)
	me.press(day.MessageID, "onb:mday:31")
	inverter := s.expect("Do you have an inverter", wait)
	me.press(inverter.MessageID, "onb:inv:yes")
	scan := s.expect("No inverter found", 2*time.Minute)
	me.press(scan.MessageID, "onb:dev:none")
	s.expect("Setup complete", wait)

	// About: a build without the stamps of the release pipeline says so.
	me.send("/about")
	if about := s.expect("About the bot", wait); !strings.Contains(about.Text, "A local or test build") {
		t.Errorf("about = %q", about.Text)
	}

	// A bill: the amount is all it takes, the card corrects the rest. A
	// date in the month the bill was shown for points at the month before;
	// the card asks and the bill stays where it was shown.
	loc, err := time.LoadLocation(homeZone)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	shown := period{time.Date(now.Year(), now.Month(), 1, 12, 0, 0, 0, loc)}.prev()
	paid := time.Date(shown.Year(), shown.Month(), 15, 12, 0, 0, 0, loc)
	me.send("/pay")
	pay := s.expect("What did you pay?", wait)
	me.press(pay.MessageID, "pay:util")
	pay = s.expect("Which utilities were paid?", wait)
	me.press(pay.MessageID, "pay:bill:water")
	s.expect("💧 Water: the bill for "+shown.month(now), wait)
	me.send("350")
	card := s.expect("✅ Recorded: 💧 Water, ₴350", wait)
	if !strings.Contains(card.Text, "The bill for "+shown.month(now)) {
		t.Errorf("card = %q", card.Text)
	}
	me.press(card.MessageID, card.button(t, "pay:fix:date:"))
	s.expect("When did you pay?", wait)
	me.send(paid.Format("02.01.2006"))
	if hint := s.expect("is it the bill for "+shown.prev().month(now)+", maybe?", wait); !strings.Contains(hint.Text, "The bill for "+shown.month(now)) {
		t.Errorf("hint = %q", hint.Text)
	}

	// The bill is deleted from the report of its month.
	me.send("📊 Reports")
	reports := s.expect("Which month to show?", wait)
	me.press(reports.MessageID, "report:m:"+shown.key())
	month := s.expect("📊 "+shown.name(), wait)
	me.press(reports.MessageID, month.button(t, "report:del:"+shown.key()))
	pick := s.expect("to fix?", wait)
	me.press(reports.MessageID, pick.button(t, "report:delp:"))
	confirm := s.expect("🗑 Delete «", wait)
	me.press(reports.MessageID, confirm.button(t, "report:delok:"))
	s.expect("🗑 Deleted", wait)
	s.expect("Nothing recorded for this month.", wait)

	// The settings of the bot: a change is stored and restarts the bot in
	// place; the update that made it is not handled again.
	me.send("/settings")
	settings := s.expectButton("set:more", wait)
	me.press(settings.MessageID, "set:bot")
	if bot := s.expect("🛠 For technicians", wait); !strings.Contains(bot.Text, "Networks searched for inverters: auto") ||
		!strings.Contains(bot.Text, "Database: homebot@db:5432/homebot") {
		t.Errorf("bot settings = %q", bot.Text)
	}
	me.press(settings.MessageID, "set:bot:subnets")
	s.expect("Which networks to scan", wait)
	me.send("192.168.77.0/24")
	s.expect("Saved. The bot restarts", wait)
	me.send("/status")
	s.expect("🏠 Home · ", time.Minute)
	if n := s.count("Saved. The bot restarts"); n != 1 {
		t.Errorf("the change was handled %d times", n)
	}
	me.send("/settings")
	settings = s.expectButton("set:more", wait)
	me.press(settings.MessageID, "set:bot")
	s.expect("Networks searched for inverters: 192.168.77.0/24", wait)

	// A restart of the container keeps the database and the home.
	s.compose("restart", "bot")
	me.send("/status")
	s.expect("🏠 Home · ", 2*time.Minute)
	if n := s.count("Before we start: where to keep the data"); n != 0 {
		t.Errorf("the set-up asked for the database over Telegram: %d prompts", n)
	}

	// The database cannot be reached at start-up: the owner is told and
	// nobody else is answered; the bot comes back by itself with it.
	s.compose("stop", "db")
	s.compose("restart", "bot")
	down := s.expect("cannot be reached", 3*time.Minute)
	if down.ChatID != owner {
		t.Errorf("told chat %d, want the owner", down.ChatID)
	}
	// The panel tells it too, and takes no database from the network.
	s.webStatus("database_down", wait)
	if code, _ := s.webGet("/api/token?token=" + token); code != http.StatusConflict {
		t.Errorf("a token while the database is down = %d", code)
	}
	down.button(t, "setup:retry")
	other := s.person(stranger)
	other.send("postgres://evil:x@evil:5432/db")
	s.compose("start", "db")
	s.expect("answers. The bot is starting", 3*time.Minute)
	for _, e := range s.all() {
		if e.ChatID == stranger {
			t.Errorf("a stranger is answered while the database is down: %q", e.Text)
		}
	}
	other.send("/start")
	if refused := s.expect("This bot is private", wait); refused.ChatID != stranger {
		t.Errorf("refusal went to %d", refused.ChatID)
	}
	me.send("/status")
	s.expect("🏠 Home · ", wait)

	// The owner switches the web panel off in the bot: it is gone after the
	// restart, the bot works on.
	me.send("/settings")
	menu := s.expectButton("set:more", wait)
	me.press(menu.MessageID, "set:bot")
	panel := s.expectButton("set:bot:web", wait)
	me.press(panel.MessageID, "set:bot:web")
	s.expect("The bot restarts", wait)
	deadline := time.Now().Add(time.Minute)
	for {
		if code, _ := s.webGet("/api/status"); code == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the web panel still answers after it was switched off")
		}
		time.Sleep(time.Second)
	}
	me.send("/status")
	s.expect("🏠 Home · ", wait)
}
