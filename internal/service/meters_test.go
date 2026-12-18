package service

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestMetersRecordValidation(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewMeters(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	p := period(2026, time.September)

	cases := []struct {
		name   string
		userID int64
		period domain.Period
		meter  domain.MeterType
		value  float64
		source domain.PaymentSource
		reason string
	}{
		{"ok", user.ID, p, domain.MeterElectricity, 12345.6, "", ""},
		{"ocr source ok", user.ID, p, domain.MeterGas, 1, domain.SourceOCR, ""},
		{"zero value ok", user.ID, p, domain.MeterColdWater, 0, "", ""},
		{"no user", 0, p, domain.MeterGas, 1, "", ReasonUser},
		{"zero period", user.ID, domain.Period{}, domain.MeterGas, 1, "", ReasonPeriod},
		{"unknown meter", user.ID, p, "steam", 1, "", ReasonMeter},
		{"negative", user.ID, p, domain.MeterGas, -1, "", ReasonValue},
		{"NaN", user.ID, p, domain.MeterGas, math.NaN(), "", ReasonValue},
		{"Inf", user.ID, p, domain.MeterGas, math.Inf(1), "", ReasonValue},
		// NUMERIC(14, 3) holds at most 99 999 999 999.999: the largest value
		// is accepted, an extra digit or an OCR misread is a validation
		// error rather than a storage failure.
		{"largest storable value", user.ID, p, domain.MeterElectricity, MaxMeterValue, "", ""},
		{"twelve integer digits", user.ID, p, domain.MeterElectricity, 123456789012, "", ReasonValue},
		{"1e11 overflows the column", user.ID, p, domain.MeterElectricity, 1e11, "", ReasonValue},
		{"OCR misread 1e15", user.ID, p, domain.MeterElectricity, 1e15, domain.SourceOCR, ReasonValue},
		{"bad source", user.ID, p, domain.MeterGas, 1, "fax", ReasonSource},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := svc.Record(ctx, tc.userID, tc.period, tc.meter, tc.value, tc.source, "photo")
			if got := ValidationReason(err); got != tc.reason {
				t.Fatalf("Record = %v (reason %q), want %q", err, got, tc.reason)
			}
			if tc.reason != "" {
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if r.ID == 0 || r.PhotoFileID != "photo" || r.TakenAt.IsZero() || r.Period != tc.period {
				t.Fatalf("reading fields wrong: %+v", r)
			}
			if tc.source == "" && r.Source != domain.SourceManual {
				t.Fatalf("empty source must default to manual: %+v", r)
			}
		})
	}
}

func TestMetersPreviousAndConsumption(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewMeters(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	aug, sep := period(2026, time.August), period(2026, time.September)

	if _, err := svc.Previous(ctx, user.ID, domain.MeterElectricity); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Previous without readings = %v, want ErrNotFound", err)
	}
	if _, err := svc.Previous(ctx, user.ID, "steam"); ValidationReason(err) != ReasonMeter {
		t.Fatalf("Previous bad meter = %v", err)
	}

	clock := time.Date(2026, time.August, 30, 10, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { clock = clock.Add(time.Hour); return clock }
	first, err := svc.Record(ctx, user.ID, aug, domain.MeterElectricity, 1000, "", "")
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	second, err := svc.Record(ctx, user.ID, sep, domain.MeterElectricity, 1150.5, "", "")
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	// A different meter must not interfere.
	if _, err := svc.Record(ctx, user.ID, sep, domain.MeterGas, 5, "", ""); err != nil {
		t.Fatalf("Record gas: %v", err)
	}

	prev, err := svc.Previous(ctx, user.ID, domain.MeterElectricity)
	if err != nil {
		t.Fatalf("Previous: %v", err)
	}
	if prev.ID != second.ID {
		t.Fatalf("Previous must return the latest reading (id %d), got %d", second.ID, prev.ID)
	}
	if got := svc.Consumption(first, second); got != 150.5 {
		t.Fatalf("Consumption = %v, want 150.5", got)
	}
	if got := svc.Consumption(nil, second); got != 0 {
		t.Fatalf("Consumption(nil, x) = %v, want 0", got)
	}

	// PreviousBefore skips readings of the period itself.
	pb, err := svc.PreviousBefore(ctx, user.ID, domain.MeterElectricity, sep)
	if err != nil {
		t.Fatalf("PreviousBefore: %v", err)
	}
	if pb.ID != first.ID {
		t.Fatalf("PreviousBefore(sep) = id %d, want %d", pb.ID, first.ID)
	}
	if _, err := svc.PreviousBefore(ctx, user.ID, domain.MeterElectricity, aug); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("PreviousBefore(aug) = %v, want ErrNotFound", err)
	}

	hist, err := svc.History(ctx, user.ID, domain.MeterElectricity, 0)
	if err != nil || len(hist) != 2 || hist[0].ID != second.ID {
		t.Fatalf("History = %v, %v", hist, err)
	}
}

func TestMetersSubmission(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewMeters(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	p := period(2026, time.September)
	now := time.Date(2026, time.September, 29, 9, 0, 0, 0, time.UTC)

	if err := svc.ConfirmSubmitted(ctx, user.ID, p, now); ValidationReason(err) != ReasonNoReadings {
		t.Fatalf("ConfirmSubmitted without readings = %v, want %q", err, ReasonNoReadings)
	}
	if err := svc.ConfirmSubmitted(ctx, user.ID, domain.Period{}, now); ValidationReason(err) != ReasonPeriod {
		t.Fatalf("zero period = %v", err)
	}
	if _, err := svc.Record(ctx, user.ID, p, domain.MeterHotWater, 42, "", ""); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if ok, _ := svc.IsSubmitted(ctx, user.ID, p); ok {
		t.Fatalf("IsSubmitted before confirmation must be false")
	}
	if err := svc.ConfirmSubmitted(ctx, user.ID, p, now); err != nil {
		t.Fatalf("ConfirmSubmitted: %v", err)
	}
	ok, err := svc.IsSubmitted(ctx, user.ID, p)
	if err != nil || !ok {
		t.Fatalf("IsSubmitted = %v, %v", ok, err)
	}
	rs, _ := svc.Readings(ctx, user.ID, p)
	if len(rs) != 1 || rs[0].SubmittedAt == nil || !rs[0].SubmittedAt.Equal(now) {
		t.Fatalf("SubmittedAt not stamped: %+v", rs)
	}
}

func TestMetersDueDates(t *testing.T) {
	loc := kyiv(t)
	svc := NewMeters(newRepos())
	s := domain.DefaultHomeSettings(1) // MeterDay 31, remind 3
	due := svc.DueDate(s, period(2026, time.February), loc)
	if !due.Equal(at(t, loc, "2026-02-28 00:00")) {
		t.Fatalf("DueDate Feb = %v", due)
	}
	if rd := svc.RemindDate(s, period(2026, time.February), loc); !rd.Equal(at(t, loc, "2026-02-25 00:00")) {
		t.Fatalf("RemindDate Feb = %v", rd)
	}
	s.MeterDay = 2
	if rd := svc.RemindDate(s, period(2026, time.March), loc); !rd.Equal(at(t, loc, "2026-02-27 00:00")) {
		t.Fatalf("RemindDate crossing month = %v", rd)
	}
}

func TestMetersUpcoming(t *testing.T) {
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	at := func(month time.Month, day int) time.Time { return time.Date(2026, month, day, 14, 0, 0, 0, kyiv) }
	jan1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		registered time.Time
		meterDay   int
		now        time.Time
		submitted  []time.Month
		want       MeterStatus // DueDate checked through its day only
		dueDay     int
	}{
		{name: "previous month overdue", registered: jan1, meterDay: 31, now: at(time.March, 10),
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.February}, DaysOverdue: 10}, dueDay: 28},
		{name: "previous submitted: current due", registered: jan1, meterDay: 31, now: at(time.March, 10), submitted: []time.Month{time.February},
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.March}, DaysUntilDue: 21}, dueDay: 31},
		{name: "current overdue", registered: jan1, meterDay: 20, now: at(time.March, 25), submitted: []time.Month{time.February},
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.March}, DaysOverdue: 5}, dueDay: 20},
		{name: "current submitted", registered: jan1, meterDay: 20, now: at(time.March, 25), submitted: []time.Month{time.February, time.March},
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.March}, Submitted: true}, dueDay: 20},
		{name: "due today", registered: jan1, meterDay: 10, now: at(time.March, 10), submitted: []time.Month{time.February},
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.March}}, dueDay: 10},
		// Registered after this month's day: it is not tracked, next month shows.
		{name: "registered after the day", registered: at(time.March, 22), meterDay: 20, now: at(time.March, 25),
			want: MeterStatus{Period: domain.Period{Year: 2026, Month: time.April}, DaysUntilDue: 26}, dueDay: 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repos := newRepos()
			user := seedUserRegistered(t, repos, "Europe/Kyiv", tc.registered)
			meters := NewMeters(repos)
			for _, m := range tc.submitted {
				p := domain.Period{Year: 2026, Month: m}
				if _, err := meters.Record(ctx, user.ID, p, domain.MeterGas, 1, "", ""); err != nil {
					t.Fatal(err)
				}
				if err := meters.ConfirmSubmitted(ctx, user.ID, p, tc.now); err != nil {
					t.Fatal(err)
				}
			}
			settings := domain.DefaultHomeSettings(user.ID)
			settings.MeterDay = tc.meterDay
			st, err := meters.Upcoming(ctx, user, settings, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if st.Period != tc.want.Period || st.Submitted != tc.want.Submitted || st.DaysOverdue != tc.want.DaysOverdue ||
				st.DaysUntilDue != tc.want.DaysUntilDue || st.DueDate.Day() != tc.dueDay {
				t.Errorf("Upcoming = %+v, want %+v (due day %d)", st, tc.want, tc.dueDay)
			}
			if wantToday := tc.name == "due today"; st.DueToday() != wantToday {
				t.Errorf("DueToday = %v, want %v", st.DueToday(), wantToday)
			}
		})
	}
}

func TestReadingDoubt(t *testing.T) {
	month := func(m time.Month) domain.Period { return domain.Period{Year: 2026, Month: m} }
	gas := []*domain.MeterReading{ // newest first
		{Period: month(time.October), Value: 1150.5},
		{Period: month(time.September), Value: 1000},
	}
	d := readingDoubt(domain.MeterGas, month(time.November), 1234567, gas)
	if d == nil || d.Suggest != 1234.567 || d.Months != 1 || d.Limit != 2000 {
		t.Fatalf("1234567 = %+v", d)
	}
	for _, v := range []float64{1234.567, 9600, 1150.5} {
		if d := readingDoubt(domain.MeterGas, month(time.November), v, gas); d != nil {
			t.Errorf("%v doubted: %+v", v, d)
		}
	}
	// Lower readings are asked about apart; nothing before, nothing to say.
	if readingDoubt(domain.MeterGas, month(time.November), 7000, gas) != nil || readingDoubt(domain.MeterGas, month(time.September), 1e7, gas) != nil {
		t.Error("doubted without a reason")
	}
	// A meter that used much gets a larger limit: five times its most;
	// two months since the previous reading, twice that.
	big := []*domain.MeterReading{{Period: month(time.March), Value: 5000}, {Period: month(time.February), Value: 4000}, {Period: month(time.February), Value: 3999}, {Period: month(time.January), Value: 3500}}
	if d := readingDoubt(domain.MeterGas, month(time.May), 14000, big); d != nil {
		t.Errorf("within 2×5×1000: %+v", d)
	}
	if d := readingDoubt(domain.MeterGas, month(time.April), 50001, big); d == nil || d.Limit != 5000 || d.Suggest != 5000.1 {
		t.Errorf("50001 = %+v", d)
	}
	// No point to move: doubted without a suggestion.
	if d := readingDoubt(domain.MeterColdWater, month(time.November), 400, []*domain.MeterReading{{Period: month(time.October), Value: 120}}); d == nil || d.Suggest != 0 {
		t.Errorf("water = %+v", d)
	}
}
