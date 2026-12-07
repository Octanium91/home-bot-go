//go:build loadtest

package scenario

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/loadtest/faketg"
	"github.com/Octanium91/home-bot-go/internal/loadtest/measure"
	"github.com/Octanium91/home-bot-go/internal/loadtest/plan"
	"github.com/Octanium91/home-bot-go/internal/loadtest/siminv"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// The events of 7.4.

func (r *run) backups() []*Inv {
	var out []*Inv
	for _, i := range r.world.Invs {
		if i.Plan.Spec.Group == siminv.GroupBackup {
			out = append(out, i)
		}
	}
	return out
}

// gridLoss takes the grid of invs away within spread, and returns when each
// lost it.
func gridLoss(ctx context.Context, invs []*Inv, spread time.Duration) {
	for k, i := range invs {
		i.Sim.SetGrid(false)
		if k < len(invs)-1 {
			_ = sleep(ctx, spread/time.Duration(max(1, len(invs)-1)))
		}
	}
}

// alerts measures, for each inverter whose grid changed at its
// GridChangedAt, the first message to each person naming it afterwards.
func (r *run) alerts(invs []*Inv, since int, until time.Time) map[string]any {
	people := []int64{plan.Owner, plan.Helper, plan.Viewer}
	entries := r.tg.Log(since)
	var lat []time.Duration
	missing := []string{}
	for _, i := range invs {
		at := i.Sim.GridChangedAt()
		for _, p := range people {
			found := false
			for _, e := range entries {
				if e.ChatID == p && e.Method == "sendMessage" && e.Status == 200 && !e.At.Before(at) && e.At.Before(until) &&
					strings.Contains(e.Text, i.Plan.Spec.Name) {
					lat = append(lat, e.At.Sub(at))
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, fmt.Sprintf("%s→%d", i.Plan.Spec.Name, p))
			}
		}
	}
	return map[string]any{"expected": len(invs) * len(people), "delivered": len(lat), "missing": missing, "latency": measure.Of(lat)}
}

// homeGrid is what the boilers saw of the home's grid since from: the
// first time they saw it false, and the last value.
func (r *run) homeGrid(from time.Time) (firstOff time.Time, last *bool, maxSize int) {
	for _, m := range r.mqtt {
		if m.Plan.Class != "boiler" {
			continue
		}
		for _, h := range m.Dev.Stats().HomeStates {
			maxSize = max(maxSize, h.Size)
			if h.At.Before(from) || h.Grid == nil {
				continue
			}
			if !*h.Grid && (firstOff.IsZero() || h.At.Before(firstOff)) {
				firstOff = h.At
			}
			g := *h.Grid
			last = &g
		}
	}
	return
}

// boilerSwitches are the boilers' reactions to the grid since from.
func (r *run) boilerSwitches(from time.Time, grid bool) []time.Time {
	var out []time.Time
	for _, m := range r.mqtt {
		if m.Plan.Class != "boiler" {
			continue
		}
		for _, s := range m.Dev.Stats().Switches {
			if !s.At.Before(from) && s.Grid == grid {
				out = append(out, s.At)
				break
			}
		}
	}
	return out
}

func (r *run) gridSchedules(ctx context.Context, event string, due time.Time, n int) []string {
	var errs []string
	ts := r.freeSchedTargets(2 * n)
	for k, t := range ts {
		value, expect := "off", "run"
		if k%2 == 1 {
			value, expect = "on", "skip"
		}
		if event == "E1b" {
			// The home follows the first inverter, which keeps its grid:
			// by the design limit the "off" ones are skipped.
			if value == "off" {
				expect = "skip(limit)"
			} else {
				expect = "run(limit)"
			}
		}
		if err := r.schedule(ctx, event, t, due, []domain.ScheduleCondition{{Kind: domain.CondGrid, Value: value}}, expect); err != nil {
			errs = append(errs, err.Error())
		}
	}
	return errs
}

// freeSchedTargets returns up to n schedule devices, Wi-Fi first.
func (r *run) freeSchedTargets(n int) []*target {
	var out []*target
	for _, t := range r.schedTargets {
		r.mu.Lock()
		busy := r.busy[t.name]
		r.mu.Unlock()
		if !busy && len(out) < n {
			out = append(out, t)
		}
	}
	return out
}

// e1: grid loss on every backup inverter within 10 s, back after GridOut.
func (r *run) e1(ctx context.Context) error { return r.gridEvent(ctx, "E1", r.backups()) }

// e1b: the same on the backup inverters but the first of the home, which
// keeps its grid: the home-level conditions follow it (limit 6).
func (r *run) e1b(ctx context.Context) error {
	b := r.backups()
	if len(b) < 2 {
		return fmt.Errorf("E1b needs two backup inverters")
	}
	return r.gridEvent(ctx, "E1b", b[1:])
}

func (r *run) gridEvent(ctx context.Context, name string, invs []*Inv) error {
	r.dropSchedules(ctx)
	due := nextMinute(90 * time.Second)
	n := 3
	if r.c.Scenario == "smoke" {
		n = 1
	}
	errs := r.gridSchedules(ctx, name, due, n)
	since := r.tg.Seq()
	from := time.Now()
	gridLoss(ctx, invs, 10*time.Second)
	lossDone := time.Now()
	if err := sleep(ctx, r.c.GridOut); err != nil {
		return err
	}
	firstOff, lastDuring, size := r.homeGrid(from)
	backFrom := time.Now()
	// Before the grid comes back: alerts takes each inverter's
	// GridChangedAt as the loss.
	lossAlerts := r.alerts(invs, since, backFrom)
	for _, i := range invs {
		i.Sim.SetGrid(true)
	}
	since2 := r.tg.Seq()
	if err := sleep(ctx, 90*time.Second); err != nil {
		return err
	}
	res := map[string]any{
		"inverters":          len(invs),
		"loss_alerts":        lossAlerts,
		"restore_alerts":     r.alerts(invs, since2, time.Now()),
		"schedule_errors":    errs,
		"home_state_max_b":   size,
		"home_grid_last":     boolOrNil(lastDuring),
		"loss_spread_s":      lossDone.Sub(from).Seconds(),
		"boilers_off_s":      secondsSince(from, r.boilerSwitches(from, false)),
		"boilers_on_s":       secondsSince(backFrom, r.boilerSwitches(backFrom, true)),
		"home_grid_off_at_s": nil,
	}
	if !firstOff.IsZero() {
		res["home_grid_off_at_s"] = firstOff.Sub(from).Seconds()
	}
	res["inverter_events"] = r.inverterEvents(ctx, from)
	r.event(name, res)
	return nil
}

func secondsSince(from time.Time, ts []time.Time) []float64 {
	var out []float64
	for _, t := range ts {
		out = append(out, t.Sub(from).Seconds())
	}
	return out
}

// inverterEvents counts the inverter events of the journal since from, and
// how many were told.
func (r *run) inverterEvents(ctx context.Context, from time.Time) map[string]any {
	rows, err := r.pool.Query(ctx, `SELECT type, count(*), count(*) FILTER (WHERE notified)
		FROM event_log WHERE category = 'inverter' AND occurred_at >= $1 GROUP BY type ORDER BY type`, from)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var typ string
		var n, told int
		if rows.Scan(&typ, &n, &told) == nil {
			out[typ] = map[string]int{"rows": n, "notified": told}
		}
	}
	return out
}

// e2: every schedule of the home due in the same minute.
func (r *run) e2(ctx context.Context) error {
	r.dropSchedules(ctx)
	due := nextMinute(75 * time.Second)
	ts := r.freeSchedTargets(r.c.Mass)
	// More schedules than devices: some devices get two (one with a
	// condition that holds).
	for k := 0; len(ts) > 0 && k < r.c.Mass; k++ {
		t := ts[k%len(ts)]
		var conds []domain.ScheduleCondition
		switch k % 3 {
		case 1:
			conds = []domain.ScheduleCondition{{Kind: domain.CondGrid, Value: "on"}}
		case 2:
			conds = []domain.ScheduleCondition{{Kind: domain.CondBatteryMin, Number: 5}}
		}
		if err := r.schedule(ctx, "E2", t, due, conds, "run"); err != nil {
			r.note("E2 schedule: %v", err)
		}
	}
	return sleep(ctx, time.Until(due)+2*time.Minute)
}

// e3: Wi-Fi devices offline (some stalled) for OfflineFor.
func (r *run) e3(ctx context.Context) error {
	var pool []*Wifi
	for _, t := range r.peopleTargets {
		if t.wifi != nil {
			pool = append(pool, t.wifi)
		}
	}
	pool = shuffled(pool, 3)
	n := min(r.c.Offline, len(pool))
	hit := pool[:n]
	var names []string
	for _, x := range hit {
		names = append(names, x.Plan.Name)
	}
	r.setBusy(names, true)
	defer r.setBusy(names, false)
	stalled := hit[:min(r.c.Stalled, n)]
	refused := hit[min(r.c.Stalled, n):]
	from := time.Now()
	faultWiFi(stalled, simnet.FaultStalled)
	faultWiFi(refused, simnet.FaultOffline)
	if err := sleep(ctx, r.c.OfflineFor); err != nil {
		return err
	}
	offline := r.countOnline(ctx, hit, false)
	back := time.Now()
	faultWiFi(hit, simnet.FaultNone)
	var reads []int
	for _, x := range hit {
		rs, _, _ := x.Sim.Stats().Snapshot()
		reads = append(reads, measure.Count(rs, from, back))
	}
	// Back online within 2 minutes (plus a tick).
	var backIn any
	for time.Since(back) < 4*time.Minute {
		if r.countOnline(ctx, hit, true) == len(hit) {
			backIn = time.Since(back).Seconds()
			break
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	healthy := map[string]bool{}
	for _, x := range hit {
		healthy[x.Plan.Name] = true
	}
	var gaps []time.Duration
	for _, x := range r.world.Bot() {
		if healthy[x.Plan.Name] || x.DBID == 0 {
			continue
		}
		rs, _, _ := x.Sim.Stats().Snapshot()
		gaps = append(gaps, measure.Intervals(rs, from, back)...)
	}
	r.event("E3", map[string]any{"devices": n, "stalled": len(stalled), "offline_in_db_at_end": offline,
		"reads_during_fault": reads, "back_online_s": backIn, "healthy_intervals": measure.Of(gaps)})
	return nil
}

// countOnline counts the devices whose online flag in the database is want.
func (r *run) countOnline(ctx context.Context, list []*Wifi, want bool) int {
	var ids []int64
	for _, x := range list {
		ids = append(ids, x.DBID)
	}
	var n int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM devices WHERE id = ANY($1) AND online = $2`, ids, want).Scan(&n)
	return n
}

// e4: wrong keys, then the right key given again through the chat for some.
func (r *run) e4(ctx context.Context) error {
	pick := func(brand string, n int, needSecret bool) []*Wifi {
		var out []*Wifi
		for _, t := range r.peopleTargets {
			x := t.wifi
			if x == nil || x.Plan.Brand != brand || needSecret && x.Plan.Secret == "" || len(out) >= n {
				continue
			}
			out = append(out, x)
		}
		return out
	}
	hit := append(append(pick(devices.BrandTuya, r.c.WrongTuya, true), pick(devices.BrandXiaomi, r.c.WrongXiaomi, true)...),
		pick(devices.BrandShelly, r.c.WrongShelly, true)...)
	var names []string
	for _, x := range hit {
		names = append(names, x.Plan.Name)
	}
	r.setBusy(names, true)
	defer r.setBusy(names, false)
	from := time.Now()
	newSecret := map[string]string{}
	for _, x := range hit {
		s := x.Plan.Secret
		switch x.Plan.Brand {
		case devices.BrandTuya:
			s = plan.TuyaKey(x.Plan.Name + "/new")
		case devices.BrandXiaomi:
			s = plan.XiaomiToken(x.Plan.Name + "/new")
		default:
			s = "pw-new-" + x.Plan.Name
		}
		newSecret[x.Plan.Name] = s
		x.Sim.SetSecret(s)
	}
	if err := sleep(ctx, r.c.WrongFor); err != nil {
		return err
	}
	offline := r.countOnline(ctx, hit, false)
	var reads []int
	for _, x := range hit {
		rs, _, _ := x.Sim.Stats().Snapshot()
		reads = append(reads, measure.Count(rs, from, time.Now()))
	}
	var rejected int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM event_log WHERE category = 'device' AND type = $1 AND occurred_at >= $2`,
		domain.EntryDeviceRejected, from).Scan(&rejected)
	// The right key through the chat for some; the others get their old
	// key back on the device.
	var answers []string
	for k, x := range hit {
		if k < r.c.RightKeys {
			text, err := r.chat.setSecret(ctx, plan.Owner, x.DBID, newSecret[x.Plan.Name])
			if err != nil {
				r.chat.note("E4 key of %s: %v", x.Plan.Name, err)
			}
			answers = append(answers, firstLine(text))
			x.BotSecret = newSecret[x.Plan.Name]
			continue
		}
		x.Sim.SetSecret(x.Plan.Secret)
	}
	r.event("E4", map[string]any{"devices": len(hit), "offline_in_db": offline, "reads_during": reads,
		"journal_rejected_rows": rejected, "key_answers": answers})
	return sleep(ctx, 90*time.Second)
}

// e5: inverters stalled, then more; /status with refresh during it.
func (r *run) e5(ctx context.Context) error {
	res := map[string]any{}
	for _, step := range []struct {
		name string
		n    int
	}{{"few", r.c.StallFew}, {"many", r.c.StallMany}} {
		var hit []*Inv
		for _, i := range r.world.Invs {
			if i.Plan.Spec.Group != siminv.GroupForeign && len(hit) < step.n {
				hit = append(hit, i)
			}
		}
		for _, i := range hit {
			_ = i.Sim.SetFault(simnet.FaultStalled)
		}
		e, err := r.chat.send(ctx, plan.Owner, "/status", 60*time.Second, func(e faketg.Entry) bool { return strings.Contains(e.Text, "Home ·") })
		if err != nil {
			res[step.name] = map[string]any{"error": "no /status: " + err.Error()}
		} else {
			started := time.Now()
			_, err := r.chat.pressOn(ctx, plan.Owner, e.MessageID, "home:refresh", 4*time.Minute, editOf(e.MessageID))
			took := time.Since(started).Seconds()
			res[step.name] = map[string]any{"stalled": len(hit), "refresh_s": took, "answered": err == nil}
		}
		for _, i := range hit {
			_ = i.Sim.SetFault(simnet.FaultNone)
		}
		if err := sleep(ctx, 20*time.Second); err != nil {
			return err
		}
	}
	r.event("E5", res)
	return nil
}

// e6: an action burst: Burst actions in a minute by the owner and the
// helper (the viewer tries too and is refused).
func (r *run) e6(ctx context.Context) error {
	targets := r.peopleTargets
	if len(targets) == 0 {
		return fmt.Errorf("no devices to act on")
	}
	from := time.Now()
	var wg sync.WaitGroup
	interval := time.Minute / time.Duration(max(1, r.c.Burst))
	for k := 0; k < r.c.Burst; k++ {
		by := plan.Owner
		if k%2 == 1 {
			by = plan.Helper
		}
		t := targets[k%len(targets)]
		wg.Go(func() { r.act(ctx, "E6", by, t) })
		if err := sleep(ctx, interval); err != nil {
			break
		}
	}
	// The viewer may not.
	viewerDenied := false
	if len(targets) > 0 {
		_, _, err := r.chat.press(ctx, plan.Viewer, fmt.Sprintf("dev:a:%d:%s", targets[0].dbID, targets[0].action), 20*time.Second,
			func(e faketg.Entry) bool {
				return e.Method == "answerCallbackQuery" || strings.HasPrefix(e.Method, "editMessage") || e.Method == "sendMessage"
			})
		viewerDenied = err == nil
	}
	wg.Wait()
	r.event("E6", map[string]any{"actions": r.c.Burst, "took_s": time.Since(from).Seconds(), "viewer_answered": viewerDenied})
	return nil
}

// e7: the bad citizens of the own devices.
func (r *run) e7(ctx context.Context) error {
	from := time.Now()
	since := r.tg.Seq()
	var wg sync.WaitGroup
	for _, m := range r.mqtt {
		if m.Plan.Class == "bad" {
			wg.Go(func() { m.Dev.Trigger(ctx, r.c.BadFor) })
		}
	}
	wg.Wait()
	if err := sleep(ctx, 10*time.Second); err != nil {
		return err
	}
	res := map[string]any{}
	for _, m := range r.mqtt {
		if m.Plan.Class != "bad" {
			continue
		}
		st := m.Dev.Stats()
		item := map[string]any{"sent": st.BadSent, "states_sent": st.StatesSent}
		if m.Plan.Bad == "flood" {
			var stored []byte
			_ = r.pool.QueryRow(ctx, `SELECT state::text FROM devices WHERE id = $1`, m.DBID).Scan(&stored)
			item["stored_seq"] = seqOf(stored)
			item["last_sent_seq"] = seqOf(st.LastState)
			item["stored_is_last"] = seqOf(stored) == seqOf(st.LastState)
		}
		if m.Plan.Bad == "notify_storm" {
			n := 0
			for _, e := range r.tg.Log(since) {
				if e.ChatID == plan.Owner && e.Method == "sendMessage" && strings.Contains(e.Text, m.Plan.ID) {
					n++
				}
			}
			item["told_owner"] = n
			item["limit_per_min"] = 6
		}
		res[m.Plan.ID] = item
	}
	var rejected int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM event_log WHERE category = 'device' AND type = $1 AND occurred_at >= $2`,
		domain.EntryDeviceRejected, from).Scan(&rejected)
	res["journal_rejected_rows"] = rejected
	r.event("E7", res)
	return nil
}

var reSeq = regexp.MustCompile(`"seq":\s*(\d+)`)

func seqOf(b []byte) int64 {
	m := reSeq.FindSubmatch(b)
	if m == nil {
		return -1
	}
	n, _ := strconv.ParseInt(string(m[1]), 10, 64)
	return n
}

// e8: the broker down during a schedule minute: the MQTT schedules wait or
// are missed, the Wi-Fi ones should run.
func (r *run) e8(ctx context.Context) error {
	r.dropSchedules(ctx)
	due := nextMinute(r.c.BrokerDown / 2)
	var wifi, mq []*target
	for _, t := range r.freeSchedTargets(len(r.schedTargets)) {
		if t.kind == "wifi" && len(wifi) < 2 {
			wifi = append(wifi, t)
		}
		if t.kind == "mqtt" && len(mq) < 2 {
			mq = append(mq, t)
		}
	}
	for _, t := range append(wifi, mq...) {
		expect := "run"
		if t.kind == "mqtt" {
			expect = ""
		}
		if err := r.schedule(ctx, "E8", t, due, nil, expect); err != nil {
			r.note("E8 schedule: %v", err)
		}
	}
	stopAt := due.Add(-r.c.BrokerDown / 2)
	if err := sleep(ctx, time.Until(stopAt)); err != nil {
		return err
	}
	if _, err := docker(ctx, "stop", "-t", "2", MQTTContainer); err != nil {
		return err
	}
	down := time.Now()
	if err := sleep(ctx, r.c.BrokerDown); err != nil {
		return err
	}
	if _, err := docker(ctx, "start", MQTTContainer); err != nil {
		return err
	}
	up := time.Now()
	off := r.bot.LogSize()
	reconnected := r.bot.WaitLog(ctx, off, "devices: connected to the broker", 2*time.Minute) == nil
	r.event("E8", map[string]any{"down_s": up.Sub(down).Seconds(), "due": due, "bot_reconnected": reconnected,
		"reconnect_s": time.Since(up).Seconds()})
	return sleep(ctx, time.Until(due.Add(r.c.BrokerDown/2+90*time.Second)))
}

// e9: Telegram down during grid-loss alerts, then strict limits for the
// rest of the run.
func (r *run) e9(ctx context.Context) error {
	b := r.backups()
	n := min(3, len(b))
	if r.c.Scenario == "smoke" {
		n = 1
	}
	hit := b[len(b)-n:]
	from := time.Now()
	r.outage(true)
	if err := r.tg.SetOutage(true); err != nil {
		r.outage(false)
		return err
	}
	gridLoss(ctx, hit, 5*time.Second)
	if err := sleep(ctx, r.c.TGOutage); err != nil {
		r.tg.SetOutage(false)
		r.outage(false)
		return err
	}
	since := r.tg.Seq()
	err := r.tg.SetOutage(false)
	r.outage(false)
	if err != nil {
		return err
	}
	back := time.Now()
	r.tg.SetMode(faketg.Strict)
	if err := sleep(ctx, 2*time.Minute); err != nil {
		return err
	}
	for _, i := range hit {
		i.Sim.SetGrid(true)
	}
	// What was told after the outage, to the owner.
	told := 0
	for _, e := range r.tg.Log(since) {
		if e.ChatID == plan.Owner && e.Method == "sendMessage" && e.Status == 200 {
			for _, i := range hit {
				if strings.Contains(e.Text, i.Plan.Spec.Name) {
					told++
					break
				}
			}
		}
	}
	if err := sleep(ctx, 90*time.Second); err != nil {
		return err
	}
	r.event("E9", map[string]any{"outage_s": back.Sub(from).Seconds(), "inverters": n,
		"messages_naming_them_after": told, "inverter_events": r.inverterEvents(ctx, from)})
	return nil
}

// e10: the database restarted.
func (r *run) e10(ctx context.Context) error {
	r.dropSchedules(ctx)
	due := nextMinute(90 * time.Second)
	for _, t := range r.freeSchedTargets(2) {
		if err := r.schedule(ctx, "E10", t, due, nil, "run"); err != nil {
			r.note("E10 schedule: %v", err)
		}
	}
	from := time.Now()
	if _, err := docker(ctx, "restart", "-t", "5", PGContainer); err != nil {
		return err
	}
	var back any
	for time.Since(from) < 2*time.Minute {
		if r.pool.Ping(ctx) == nil {
			back = time.Since(from).Seconds()
			break
		}
		_ = sleep(ctx, time.Second)
	}
	r.event("E10", map[string]any{"db_back_s": back, "bot_running": r.bot.Running()})
	return sleep(ctx, time.Until(due)+2*time.Minute)
}

// e11: the bot killed while a run is started (its device stalls the
// action), then started again.
func (r *run) e11(ctx context.Context) error {
	r.dropSchedules(ctx)
	due := nextMinute(75 * time.Second)
	ts := r.freeSchedTargets(len(r.schedTargets))
	var stall, other *target
	for _, t := range ts {
		if t.kind == "wifi" && stall == nil {
			stall = t
		} else if other == nil {
			other = t
		}
	}
	if stall == nil {
		return fmt.Errorf("no Wi-Fi device to schedule")
	}
	if err := r.schedule(ctx, "E11", stall, due, nil, "unknown"); err != nil {
		return err
	}
	if other != nil {
		if err := r.schedule(ctx, "E11", other, due, nil, ""); err != nil {
			return err
		}
	}
	stall.wifi.Sim.Behaviour().SetFault(simnet.FaultStalled)
	defer stall.wifi.Sim.Behaviour().SetFault(simnet.FaultNone)
	if err := sleep(ctx, time.Until(due)); err != nil {
		return err
	}
	// Kill as soon as the run is claimed.
	killed := false
	for time.Since(due) < 40*time.Second {
		var n int
		_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM device_schedule_runs r JOIN device_schedules s ON s.id = r.schedule_id
			WHERE s.device_id = $1 AND r.status = 'started'`, stall.dbID).Scan(&n)
		if n > 0 {
			r.bot.Kill()
			killed = true
			break
		}
		_ = sleep(ctx, 200*time.Millisecond)
	}
	if !killed {
		r.bot.Kill()
	}
	killedAt := time.Now()
	stall.wifi.Sim.Behaviour().SetFault(simnet.FaultNone)
	if err := sleep(ctx, 10*time.Second); err != nil {
		return err
	}
	if err := r.bot.Start(); err != nil {
		return err
	}
	if err := r.bot.WaitDebug(ctx, 2*time.Minute); err != nil {
		return err
	}
	r.event("E11", map[string]any{"killed_with_run_started": killed, "down_s": time.Since(killedAt).Seconds()})
	return sleep(ctx, 2*time.Minute)
}

// e12: the network search on the loopback network.
func (r *run) e12(ctx context.Context) error {
	started := time.Now()
	e, _, err := r.chat.press(ctx, plan.Owner, "wf:scan", 60*time.Second, func(e faketg.Entry) bool {
		return strings.HasPrefix(e.Method, "editMessage") && (strings.Contains(e.Text, "Found on the network") ||
			strings.Contains(e.Text, "found nothing") || strings.Contains(e.Text, "failed") || strings.Contains(e.Text, "Nothing"))
	})
	tuya := 0
	for _, x := range r.world.Wifis {
		if x.Plan.Brand == devices.BrandTuya {
			tuya++
		}
	}
	// Samples of the other brands + Matter + every Tuya device beaconing.
	expected := 6 + r.fleet.Matter + tuya
	res := map[string]any{"expected_at_least": expected, "matter": r.fleet.Matter,
		"mdns_answers": r.world.Responder.Queries.Load(), "ssdp_searches": r.world.Responder.Searches.Load()}
	if err != nil {
		res["error"] = err.Error()
		r.event("E12", res)
		return nil
	}
	m := regexp.MustCompile(`Found on the network: (\d+)`).FindStringSubmatch(e.Text)
	if m != nil {
		n, _ := strconv.Atoi(m[1])
		res["found"] = n
	}
	marks := map[string]int{}
	for _, b := range e.ButtonList() {
		if strings.HasPrefix(b.Data, "wf:f:") {
			mark, _, _ := strings.Cut(b.Text, " ")
			marks[mark]++
			for _, brand := range []string{"Matter", "Shelly", "Tasmota", "Sonoff", "Yeelight", "Tuya", "Xiaomi"} {
				if strings.Contains(b.Text, brand) {
					marks[brand]++
				}
			}
		}
	}
	res["buttons"] = marks
	res["took_s"] = e.At.Sub(started).Seconds()
	r.event("E12", res)
	return nil
}

func boolOrNil(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}
