package telegram

import "testing"

// navigation_test.go checks how a person moves between the screens: every
// screen below the first one has a Back to where it was opened from, the
// first ones close, and the buttons of older messages still open something.

// lastButton is the callback data of the last button of the message.
func lastButton(m sentMessage) string {
	data := m.inlineData()
	if len(data) == 0 {
		return ""
	}
	return data[len(data)-1]
}

// keyboardNow is the callback data of the keyboard the message has now: the
// one set last, or the one it was sent with.
func (tb *testBot) keyboardNow(m sentMessage) []string {
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	for i := len(tb.api.markups) - 1; i >= 0; i-- {
		if tb.api.markups[i].messageID == m.messageID {
			return tb.api.markups[i].inlineData()
		}
	}
	return m.inlineData()
}

// TestPickersGoBack: the pickers of the settings have a Back.
func TestPickersGoBack(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	menu := tb.api.last()

	tb.press(t, menu.messageID, cbSet+"lang")
	if got := lastButton(tb.api.last()); got != cbSet+"menu" {
		t.Errorf("the language picker ends with %q, want the Back to the settings", got)
	}
	tb.press(t, menu.messageID, cbSet+"rent:currency")
	if got := lastButton(tb.api.last()); got != cbSet+"rent" {
		t.Errorf("the currency picker ends with %q, want the Back to the rent", got)
	}
}

// TestListsClose: the first screen of the lists closes.
func TestListsClose(t *testing.T) {
	tb := newTestBot(t)
	withLists(tb)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/lists")
	lists := tb.api.last()
	if got := lastButton(lists); got != cbLists+"close" {
		t.Fatalf("the lists end with %q, want Close", got)
	}
	tb.press(t, lists.messageID, cbLists+"close")
	if kb := tb.keyboardNow(lists); len(kb) != 0 {
		t.Errorf("after Close the buttons stay: %v", kb)
	}
}
