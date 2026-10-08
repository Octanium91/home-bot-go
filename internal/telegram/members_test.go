package telegram

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// members_test.go covers the people of the home: the private bot, the
// invitations, what each role may do, the superuser's changes and who
// recorded what.

// person is another Telegram user writing to the bot.
type person struct {
	id   int64
	name string
	lang string
}

var (
	ivan = person{id: 5151, name: "Ivan", lang: "uk"}
	olga = person{id: 5252, name: "Olga", lang: "en"}
)

// send delivers a message (a command, or text) from p.
func (tb *testBot) send(t *testing.T, p person, text string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID:   tb.nextMsg,
		From: &models.User{ID: p.id, FirstName: p.name, LanguageCode: p.lang},
		Chat: models.Chat{ID: p.id},
		Text: text,
	}})
}

// tap delivers a button press of p on message msgID.
func (tb *testBot) tap(t *testing.T, p person, msgID int, data string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID:   fmt.Sprintf("cb%d", tb.nextMsg),
		From: models.User{ID: p.id, FirstName: p.name, LanguageCode: p.lang},
		Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: msgID, Chat: models.Chat{ID: p.id}},
		},
	}})
}

// lastTo returns the newest message sent to (or edited in) chat.
func (tb *testBot) lastTo(t *testing.T, chat int64) sentMessage {
	t.Helper()
	msgs := tb.api.all()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].chatID == chat {
			return msgs[i]
		}
	}
	t.Fatalf("nothing was sent to chat %d", chat)
	return sentMessage{}
}

var inviteLink = regexp.MustCompile(`https://t\.me/home_test_bot\?start=([A-Za-z0-9_-]+)`)

// invite makes an invitation for role through /users and returns the token
// of its link.
func (tb *testBot) invite(t *testing.T, role domain.Role) string {
	t.Helper()
	tb.text(t, "/users")
	menu := tb.expectLast(t, "People of the home")
	tb.press(t, menu.messageID, cbUsers+"inv")
	tb.press(t, menu.messageID, cbUsers+"inv:"+string(role))
	link := tb.expectLast(t, "🔗 The invitation is ready ("+tb.roleName(domain.LangEN, role)+")")
	m := inviteLink.FindStringSubmatch(link.text)
	if m == nil {
		t.Fatalf("no link in %q", link.text)
	}
	return m[1]
}

// join brings p into the home with token and returns their user.
func (tb *testBot) join(t *testing.T, p person, token string) *domain.User {
	t.Helper()
	tb.send(t, p, "/start "+token)
	u, err := tb.deps.Repos.Users.GetByTelegramID(context.Background(), p.id)
	if err != nil {
		t.Fatalf("%s did not join: %v", p.name, err)
	}
	return u
}

// TestPrivateBot: nobody gets in without an invitation, and is told so in
// their Telegram language; a link that does not work says so.
func TestPrivateBot(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.send(t, ivan, "/start")
	if m := tb.lastTo(t, ivan.id); !strings.HasPrefix(m.text, "🔒 Це особистий бот") {
		t.Errorf("stranger = %q", m.text)
	}
	tb.send(t, ivan, "/start not-a-token")
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Це посилання-запрошення не діє") {
		t.Errorf("wrong link = %q", m.text)
	}
	tb.tap(t, ivan, 1, cbSet+"menu")
	if got := tb.lastAnswer(); !strings.Contains(got, "Це особистий бот") {
		t.Errorf("button of a stranger = %q", got)
	}
	if _, err := tb.deps.Repos.Users.GetByTelegramID(context.Background(), ivan.id); err == nil {
		t.Error("a stranger must not be stored")
	}
}

// TestInvitationJoinsTheHome: the superuser invites, the newcomer joins with
// the link in their language and role, the superuser is told; the link
// works once.
func TestInvitationJoinsTheHome(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	token := tb.invite(t, domain.RoleAdmin)
	link := tb.api.last()
	if !strings.Contains(link.text, "it works once, until") || !link.hasButton(cbUsers+"revoke:1") || !link.hasButton(cbUsers+"ttl:1:admin:168") {
		t.Errorf("invitation = %q %v", link.text, link.inlineData())
	}
	// The link goes to the person through Telegram's share screen.
	kb := link.markup.(*models.InlineKeyboardMarkup)
	if share := kb.InlineKeyboard[0][0]; share.Text != "📤 Send" || !strings.HasPrefix(share.URL, "https://t.me/share/url?url=https%3A%2F%2Ft.me%2Fhome_test_bot%3Fstart%3D"+token) {
		t.Errorf("share button = %+v", share)
	}
	if got := tb.buttonText(t, link, cbUsers+"ttl:1:admin:168"); got != "⏱ Valid: 1 day — change" {
		t.Errorf("lifetime button = %q", got)
	}
	// Another lifetime withdraws the link and makes a new one.
	tb.press(t, link.messageID, cbUsers+"ttl:1:admin:168")
	longer := tb.api.last()
	if !longer.hasButton(cbUsers+"revoke:2") || !longer.hasButton(cbUsers+"ttl:2:admin:1") {
		t.Fatalf("a week's link = %q %v", longer.text, longer.inlineData())
	}
	tb.send(t, olga, "/start "+token)
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "invitation link does not work") {
		t.Errorf("the replaced link = %q", m.text)
	}
	token = inviteLink.FindStringSubmatch(longer.text)[1]

	member := tb.join(t, ivan, token)
	if member.Role != domain.RoleAdmin || member.HomeID != tb.user(t).ID || member.Language != domain.LangUK || member.Name != "Ivan" {
		t.Fatalf("member = %+v", member)
	}
	welcome := tb.lastTo(t, ivan.id)
	if !strings.Contains(welcome.text, "Ласкаво просимо! Вас запросив(ла)") ||
		!strings.Contains(welcome.text, "Ви записуєте оплати") || strings.Contains(welcome.text, "/settings") {
		t.Errorf("welcome =\n%s", welcome.text)
	}
	if kb, ok := welcome.markup.(*models.ReplyKeyboardMarkup); !ok || strings.Contains(fmt.Sprint(kb.Keyboard), "Люди") ||
		!strings.Contains(fmt.Sprint(kb.Keyboard), "Налаштування") {
		t.Errorf("menu of an administrator = %+v", welcome.markup)
	}
	if m := tb.lastTo(t, tgChat); m.text != "👋 New in the home: Ivan (helper)." || !m.hasButton(cbUsers+"m:"+strconv.FormatInt(member.ID, 10)) {
		t.Errorf("superuser told = %q %v", m.text, m.inlineData())
	}

	tb.send(t, olga, "/start "+token)
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "invitation link does not work") {
		t.Errorf("a used link = %q", m.text)
	}
	tb.text(t, "/users")
	list := tb.expectLast(t, "👑")
	if !strings.Contains(list.text, "🧾 Ivan — helper") || !list.hasButton(cbUsers+fmt.Sprintf("m:%d", member.ID)) {
		t.Errorf("people = %q %v", list.text, list.inlineData())
	}
}

// TestObserverReadsOnly: an observer sees the home status without the
// money and gets refused everything else.
func TestObserverReadsOnly(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.join(t, olga, tb.invite(t, domain.RoleObserver))

	tb.send(t, olga, "/status")
	status := tb.lastTo(t, olga.id)
	if strings.Contains(status.text, "Rent") || strings.Contains(status.text, "Utilities") || strings.Contains(status.text, "Meter readings") ||
		!strings.HasPrefix(status.text, "🏠 Home · ") {
		t.Errorf("observer status =\n%s", status.text)
	}
	if status.hasButton(cbInv + "rescan") {
		t.Error("an observer cannot scan for inverters")
	}
	// Their settings are their own: the alerts that reach them, the
	// language.
	tb.send(t, olga, "/settings")
	mine := tb.lastTo(t, olga.id)
	if mine.text != "⚙️ Your settings" || !mine.hasButton(cbMe+"alerts") || mine.hasButton(cbSet+"rent") {
		t.Fatalf("an observer's settings = %q %v", mine.text, mine.inlineData())
	}
	tb.tap(t, olga, mine.messageID, cbMe+"alerts")
	alerts := tb.lastTo(t, olga.id)
	if got := tb.buttonText(t, alerts, cbMe+"lvl:all"); got != "✅ 🔔 All" {
		t.Errorf("level button = %q (%v)", got, alerts.inlineData())
	}
	tb.tap(t, olga, alerts.messageID, cbMe+"lvl:important")
	tb.tap(t, olga, alerts.messageID, cbMe+"night")
	viewer, _ := tb.db.repos().Users.GetByTelegramID(context.Background(), olga.id)
	if viewer.Alerts != domain.AlertsImportant || !viewer.QuietNight {
		t.Errorf("the observer's alerts = %q, quiet night %v", viewer.Alerts, viewer.QuietNight)
	}
	if got := tb.buttonText(t, tb.lastTo(t, olga.id), cbMe+"lvl:important"); got != "✅ ❗ Important only" {
		t.Errorf("picked level = %q", got)
	}
	tb.tap(t, olga, alerts.messageID, cbMe+"lvl:loud")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("an unknown level = %q", got)
	}
	tb.tap(t, olga, alerts.messageID, cbSet+"rent")
	if got := tb.lastAnswer(); !strings.Contains(got, "Not available for your role") {
		t.Errorf("the settings of the home = %q", got)
	}
	for _, cmd := range []string{"/pay", "/meters", "/current_month", "/report", "/users", "/reset", "/rescan"} {
		tb.send(t, olga, cmd)
		if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "Not available for your role (viewer)") {
			t.Errorf("%s = %q", cmd, m.text)
		}
	}
	tb.tap(t, olga, 1, cbPay+"utility")
	if got := tb.lastAnswer(); !strings.Contains(got, "Not available for your role") {
		t.Errorf("pay button = %q", got)
	}
	tb.tap(t, olga, 1, cbSet+"menu")
	if got := tb.lastAnswer(); !strings.Contains(got, "Not available for your role") {
		t.Errorf("settings button = %q", got)
	}
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: tb.nextMsg, From: &models.User{ID: olga.id, FirstName: olga.name, LanguageCode: olga.lang}, Chat: models.Chat{ID: olga.id},
		Photo: []models.PhotoSize{{FileID: "olga-photo", Width: 800, Height: 600}},
	}})
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "Not available for your role") {
		t.Errorf("photo of an observer = %q", m.text)
	}
	tb.db.mu.Lock()
	photos := len(tb.db.photos)
	tb.db.mu.Unlock()
	if photos != 0 {
		t.Error("an observer's photo must not be stored")
	}
	tb.send(t, olga, "/help")
	if m := tb.lastTo(t, olga.id); strings.Contains(m.text, "Record payment") || !strings.Contains(m.text, "🏠 Home") || !strings.Contains(m.text, "inverter alerts") {
		t.Errorf("observer help =\n%s", m.text)
	}
}

// TestAdministratorRecords: an administrator records for the home (the
// payments name them), sees the money, and cannot change the settings.
func TestAdministratorRecords(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	admin := tb.join(t, olga, tb.invite(t, domain.RoleAdmin))
	owner := tb.user(t)

	tb.send(t, olga, "/settings")
	if m := tb.lastTo(t, olga.id); m.text != "⚙️ Your settings" || m.hasButton(cbSet+"rent") {
		t.Errorf("settings of an administrator = %q %v", m.text, m.inlineData())
	}
	tb.send(t, olga, "/pay")
	menu := tb.lastTo(t, olga.id)
	tb.tap(t, olga, menu.messageID, cbPay+"total")
	tb.send(t, olga, "320")
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "✅ Recorded: 🧾 Utilities (one sum), ₴320") {
		t.Fatalf("bill of an administrator = %q", m.text)
	}
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].UserID != owner.ID || pays[0].CreatedBy != admin.ID {
		t.Fatalf("payments = %+v", pays)
	}

	// The utilities are for the month before: the superuser's report of it
	// names who recorded them.
	tb.text(t, "📊 Reports")
	reports := tb.expectLast(t, "Which month to show?")
	tb.press(t, reports.messageID, cbReport+"m:2026-02")
	if got := tb.api.last().text; !strings.Contains(got, "   🧾 Utilities (one sum): ₴320 · Mar 10 · 👤 Olga") {
		t.Errorf("report of the superuser:\n%s", got)
	}

	// The rent recorded by one tells the others who record (their
	// reminders stop); the one who recorded it is not told.
	before := len(tb.api.all())
	tb.send(t, olga, "/pay")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, cbPay+"rent")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, cbPay+"rent:paid:2026-02")
	if m := tb.lastTo(t, tgChat); m.text != "🏠 The rent for February 2026 is paid: ₴12,000.50 · 👤 Olga" {
		t.Errorf("the superuser told = %q", m.text)
	}
	var told int
	for _, m := range tb.api.all()[before:] {
		if strings.HasPrefix(m.text, "🏠 The rent for February 2026 is paid") {
			told++
		}
	}
	if told != 1 {
		t.Errorf("told %d times, want once", told)
	}
	tb.send(t, olga, "/status")
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "Rent") {
		t.Errorf("an administrator sees the money:\n%s", m.text)
	}
}

// TestSuperuserManagesMembers: the role, a block and the removal reach the
// member; a removed member's records keep their name.
func TestSuperuserManagesMembers(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	member := tb.join(t, ivan, tb.invite(t, domain.RoleAdmin))
	id := fmt.Sprintf("%d", member.ID)
	ctx := domain.WithActor(context.Background(), member.ID)
	if _, err := tb.deps.Bills.Add(ctx, tb.user(t).ID, domain.CategoryGas, 1000, domain.CurrencyUAH, period(time.March), time.Time{}, "", ""); err != nil {
		t.Fatal(err)
	}

	tb.text(t, "/users")
	menu := tb.expectLast(t, "People of the home")
	tb.press(t, menu.messageID, cbUsers+"m:"+id)
	card := tb.expectLast(t, "Ivan")
	if !strings.Contains(card.text, "Role: helper") || !card.hasButton(cbUsers+"role:"+id+":observer") {
		t.Fatalf("card = %q %v", card.text, card.inlineData())
	}
	tb.press(t, menu.messageID, cbUsers+"role:"+id+":observer")
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Ваша роль у домі тепер: спостерігач") {
		t.Errorf("member told of the role = %q", m.text)
	}
	tb.send(t, ivan, "/pay")
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Недоступно для вашої ролі") {
		t.Errorf("/pay of an observer = %q", m.text)
	}

	if cmds := tb.api.chatCommands(ivan.id); !slices.Contains(cmds, cmdStatus) {
		t.Errorf("the member's menu = %v", cmds)
	}
	tb.press(t, menu.messageID, cbUsers+"block:"+id)
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Ваш доступ до бота закрито") {
		t.Errorf("member told of the block = %q", m.text)
	}
	if cmds := tb.api.chatCommands(ivan.id); cmds != nil {
		t.Errorf("a blocked member keeps the menu %v", cmds)
	}
	tb.send(t, ivan, "/status")
	if m := tb.lastTo(t, ivan.id); !strings.HasPrefix(m.text, "🔒 Це особистий бот") {
		t.Errorf("a blocked member = %q", m.text)
	}
	tb.press(t, menu.messageID, cbUsers+"unblock:"+id)
	if cmds := tb.api.chatCommands(ivan.id); !slices.Contains(cmds, cmdStatus) {
		t.Errorf("an unblocked member's menu = %v", cmds)
	}
	tb.send(t, ivan, "/status")
	if m := tb.lastTo(t, ivan.id); !strings.HasPrefix(m.text, "🏠 Дім · ") {
		t.Errorf("an unblocked member = %q", m.text)
	}

	tb.press(t, menu.messageID, cbUsers+"del:"+id)
	tb.expectLast(t, "Remove Ivan from the home?")
	tb.press(t, menu.messageID, cbUsers+"delok:"+id)
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Вас більше немає в домі") {
		t.Errorf("member told of the removal = %q", m.text)
	}
	if cmds := tb.api.chatCommands(ivan.id); cmds != nil {
		t.Errorf("a removed member keeps the menu %v", cmds)
	}
	tb.send(t, ivan, "/status")
	if m := tb.lastTo(t, ivan.id); !strings.HasPrefix(m.text, "🔒 Це особистий бот") {
		t.Errorf("a removed member = %q", m.text)
	}
	tb.text(t, "/current_month")
	if got := tb.api.last().text; !strings.Contains(got, "👤 Ivan (no longer in the home)") {
		t.Errorf("the record of a removed member:\n%s", got)
	}
	tb.text(t, "/users")
	if got := tb.api.last().text; strings.Contains(got, "Ivan") {
		t.Errorf("a removed member is not listed:\n%s", got)
	}

	// Back with a new invitation, as an observer this time.
	again := tb.join(t, ivan, tb.invite(t, domain.RoleObserver))
	if again.ID != member.ID || again.Role != domain.RoleObserver {
		t.Errorf("back = %+v", again)
	}
}

// TestWithdrawnInvitation: a withdrawn link lets nobody in.
func TestWithdrawnInvitation(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	token := tb.invite(t, domain.RoleObserver)
	tb.text(t, "/users")
	menu := tb.expectLast(t, "People of the home")
	if !menu.hasButton(cbUsers + "links") {
		t.Fatalf("menu = %v", menu.inlineData())
	}
	tb.press(t, menu.messageID, cbUsers+"links")
	links := tb.expectLast(t, "Unused invitation links")
	if !strings.Contains(links.text, "1. viewer, valid until") {
		t.Errorf("links = %q", links.text)
	}
	tb.press(t, menu.messageID, cbUsers+"revoke:1")
	tb.expectLast(t, "There are none.")
	tb.send(t, olga, "/start "+token)
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "invitation link does not work") {
		t.Errorf("a withdrawn link = %q", m.text)
	}
}

// TestDemotedMemberLosesTheDialogue: a dialogue started under a role that
// changed ends at the next step.
func TestDemotedMemberLosesTheDialogue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	member := tb.join(t, olga, tb.invite(t, domain.RoleAdmin))
	tb.send(t, olga, "/pay")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, cbPay+"total")
	// Demoted behind the dialogue's back (the card of the superuser does it
	// through the machine, this skips it).
	if err := tb.deps.Repos.Users.SetRole(context.Background(), member.ID, domain.RoleObserver); err != nil {
		t.Fatal(err)
	}
	tb.send(t, olga, "320")
	if m := tb.lastTo(t, olga.id); !strings.Contains(m.text, "Not available for your role (viewer)") {
		t.Errorf("step after the demotion = %q", m.text)
	}
	if len(tb.payments(t)) != 0 {
		t.Error("nothing may be recorded")
	}
	sess, _ := tb.fsm.Current(context.Background(), member.ID)
	if sess != nil {
		t.Errorf("dialogue left = %+v", sess)
	}
}

// TestPhotoFailuresForTheOwner: why the readers failed is told to the owner
// of the home, who can set them up; a helper's card says nothing about
// servers.
func TestPhotoFailuresForTheOwner(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, nil, fmt.Errorf("dial: %w", ocr.ErrUnavailable))
	tb.join(t, olga, tb.invite(t, domain.RoleAdmin))
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: tb.nextMsg, From: &models.User{ID: olga.id, FirstName: olga.name, LanguageCode: olga.lang}, Chat: models.Chat{ID: olga.id},
		Photo: []models.PhotoSize{{FileID: "olga-meter", Width: 800, Height: 600}},
	}})
	tb.readPhotos()
	helper := tb.lastTo(t, olga.id)
	if !strings.HasPrefix(helper.text, "📷 Could not read the numbers automatically.") || strings.Contains(helper.text, "Why:") || strings.Contains(helper.text, "Home server") {
		t.Errorf("the helper's card = %q", helper.text)
	}
	owner := tb.photoAndRead(t, "owner-meter", "")
	if !strings.Contains(owner.text, "Why:\n• 🏠 Home server: does not answer") {
		t.Errorf("the owner's card = %q", owner.text)
	}
}

// TestPhotoOfARemovedSenderGoesToTheSuperuser: a photo waiting for the
// readers while its sender left the home shows its card to the superuser.
func TestPhotoOfARemovedSenderGoesToTheSuperuser(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(10, domain.MeterGas), nil)
	member := tb.join(t, olga, tb.invite(t, domain.RoleAdmin))
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: tb.nextMsg, From: &models.User{ID: olga.id, FirstName: olga.name, LanguageCode: olga.lang}, Chat: models.Chat{ID: olga.id},
		Photo: []models.PhotoSize{{FileID: "olga-meter", Width: 800, Height: 600}},
	}})
	p := tb.lastPhoto(t)
	if p.UserID != tb.user(t).ID || p.SentBy != member.ID || p.ChatID != olga.id {
		t.Fatalf("photo = %+v", p)
	}
	if _, err := tb.deps.Home.RemoveMember(context.Background(), tb.user(t).ID, member.ID); err != nil {
		t.Fatal(err)
	}
	tb.readPhotos()
	card := tb.lastTo(t, tgChat)
	if !strings.HasPrefix(card.text, "🔥 Gas · March\nIn the photo: 10") || !card.hasButton(photoData("ok", p.ID)) {
		t.Fatalf("the superuser's card = %q %v", card.text, card.inlineData())
	}
	if p := tb.storedPhoto(t, p.ID); p.ChatID != tgChat || p.SentBy != tb.user(t).ID {
		t.Errorf("handed over = %+v", p)
	}
}

// TestResetTellsTheMembers: /reset names the people of the home it takes
// with it; they are told and lose their menu.
func TestResetTellsTheMembers(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.join(t, ivan, tb.invite(t, domain.RoleAdmin))
	tb.text(t, "/reset")
	confirm := tb.expectLast(t, "The people of the home lose their access too: Ivan.")
	tb.press(t, confirm.messageID, cbReset+"yes")
	tb.press(t, confirm.messageID, cbReset+"sure")
	if m := tb.lastTo(t, ivan.id); !strings.Contains(m.text, "Вас більше немає в домі") {
		t.Errorf("the member after the reset = %q", m.text)
	}
	if cmds := tb.api.chatCommands(ivan.id); cmds != nil {
		t.Errorf("the member keeps the menu %v", cmds)
	}
	tb.send(t, ivan, "/status")
	if m := tb.lastTo(t, ivan.id); !strings.HasPrefix(m.text, "🔒 Це особистий бот") {
		t.Errorf("the member after the reset = %q", m.text)
	}
}

// TestStrangersMenuIsStartOnly: the menu of the chats without one of their
// own offers /start only.
func TestStrangersMenuIsStartOnly(t *testing.T) {
	tb := newTestBot(t)
	tb.setCommands(context.Background())
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	if len(tb.api.commands) == 0 {
		t.Fatal("no menu published")
	}
	for _, p := range tb.api.commands {
		if p.Scope != nil || len(p.Commands) != 1 || p.Commands[0].Command != cmdStart {
			t.Errorf("default menu = %+v", p)
		}
	}
}
