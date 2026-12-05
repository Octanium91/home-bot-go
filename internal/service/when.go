package service

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// When is the day and maybe the time a plan's text names.
type When struct {
	// Date is the local day (midnight UTC of it), zero for none; Minutes
	// the time after midnight, -1 for none.
	Date    time.Time
	Minutes int
}

var (
	reTime = regexp.MustCompile(`(?i)(?:^|\s)(?:в|во|о|об|у|at|@)?\s*([01]?\d|2[0-3])[:.]([0-5]\d)(?:\s|$|[,.!?])`)
	reDate = regexp.MustCompile(`(?:^|\s)(?:на\s+)?(\d{1,2})[./](\d{1,2})(?:[./](\d{2}|\d{4}))?(?:\s|$|[,!?])`)
	// relDays and weekdays name days in Russian, Ukrainian and English;
	// a preposition before them goes with them.
	relDays = map[string]int{
		"сегодня": 0, "сьогодні": 0, "today": 0,
		"завтра": 1, "tomorrow": 1,
		"послезавтра": 2, "післязавтра": 2,
	}
	weekdays = map[string]time.Weekday{
		"понедельник": time.Monday, "понеділок": time.Monday, "monday": time.Monday,
		"вторник": time.Tuesday, "вівторок": time.Tuesday, "tuesday": time.Tuesday,
		"среду": time.Wednesday, "среда": time.Wednesday, "середу": time.Wednesday, "середа": time.Wednesday, "wednesday": time.Wednesday,
		"четверг": time.Thursday, "четвер": time.Thursday, "thursday": time.Thursday,
		"пятницу": time.Friday, "пятница": time.Friday, "пʼятницю": time.Friday, "п'ятницю": time.Friday, "пʼятниця": time.Friday,
		"п'ятниця": time.Friday, "friday": time.Friday,
		"субботу": time.Saturday, "суббота": time.Saturday, "суботу": time.Saturday, "субота": time.Saturday, "saturday": time.Saturday,
		"воскресенье": time.Sunday, "неділю": time.Sunday, "неділя": time.Sunday, "sunday": time.Sunday,
	}
	prepositions = map[string]bool{"в": true, "во": true, "у": true, "на": true, "on": true, "this": true}
)

// ParseWhen finds the day and the time a plan's text names ("Guests 20.12
// 18:00", "Кино завтра в 19:00", "Лікар у середу о 15:30") and returns the
// text without them. A date without a year that has passed this year is
// next year's; a weekday is its next one (today when it is today's). A
// time without a day is today's, or tomorrow's when it has passed.
func ParseWhen(text string, now time.Time) (rest string, w When) {
	w.Minutes = -1
	rest = " " + strings.TrimSpace(text) + " "
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var day time.Time

	if m := reDate.FindStringSubmatchIndex(rest); m != nil {
		d, _ := strconv.Atoi(rest[m[2]:m[3]])
		mo, _ := strconv.Atoi(rest[m[4]:m[5]])
		year := now.Year()
		explicit := m[6] >= 0
		if explicit {
			year, _ = strconv.Atoi(rest[m[6]:m[7]])
			if year < 100 {
				year += 2000
			}
		}
		if mo >= 1 && mo <= 12 && d >= 1 && d <= daysIn(year, time.Month(mo)) {
			day = time.Date(year, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
			if !explicit && day.Before(today.AddDate(0, 0, -1)) {
				day = day.AddDate(1, 0, 0)
			}
			rest = rest[:m[0]] + " " + rest[m[1]:]
		}
	}
	if m := reTime.FindStringSubmatchIndex(rest); m != nil {
		h, _ := strconv.Atoi(rest[m[2]:m[3]])
		mi, _ := strconv.Atoi(rest[m[4]:m[5]])
		w.Minutes = h*60 + mi
		end := m[1]
		if c := rest[end-1]; c != ' ' {
			end-- // keep the punctuation that ended the time
		}
		rest = rest[:m[0]] + " " + rest[end:]
	}
	if day.IsZero() {
		words := strings.Fields(rest)
		for i, word := range words {
			key := strings.ToLower(strings.Trim(word, ",.!?"))
			n, rel := relDays[key]
			wd, isWeekday := weekdays[key]
			if !rel && !isWeekday {
				continue
			}
			if rel {
				day = today.AddDate(0, 0, n)
			} else {
				day = today.AddDate(0, 0, (int(wd)-int(today.Weekday())+7)%7)
			}
			from := i
			if i > 0 && prepositions[strings.ToLower(words[i-1])] {
				from = i - 1
			}
			words = append(words[:from], words[i+1:]...)
			rest = " " + strings.Join(words, " ") + " "
			break
		}
	}
	if day.IsZero() && w.Minutes >= 0 {
		day = today
		if w.Minutes < now.Hour()*60+now.Minute() {
			day = today.AddDate(0, 0, 1)
		}
	}
	w.Date = day
	rest = strings.Join(strings.Fields(rest), " ")
	rest = strings.TrimRight(strings.TrimSpace(rest), ",;:-–—")
	return strings.TrimSpace(rest), w
}

func daysIn(year int, m time.Month) int {
	return time.Date(year, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
