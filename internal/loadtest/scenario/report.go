//go:build loadtest

package scenario

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Octanium91/home-bot-go/internal/loadtest/faketg"
	"github.com/Octanium91/home-bot-go/internal/loadtest/measure"
)

// runRow is one run of a schedule as the database had it.
type runRow struct {
	ScheduleID int64     `json:"schedule_id"`
	Due        time.Time `json:"due"`
	Status     string    `json:"status"`
	Text       string    `json:"text,omitempty"`
	At         time.Time `json:"at"`
}

var (
	keptMu sync.Mutex
	kept   = map[string]runRow{}
)

// keepRuns copies the runs of the schedules (deleting a schedule deletes
// its runs).
func (r *run) keepRuns(ctx context.Context) {
	rows, err := r.pool.Query(ctx, `SELECT schedule_id, due_at, status, text, at FROM device_schedule_runs`)
	if err != nil {
		return
	}
	defer rows.Close()
	keptMu.Lock()
	defer keptMu.Unlock()
	for rows.Next() {
		var x runRow
		if rows.Scan(&x.ScheduleID, &x.Due, &x.Status, &x.Text, &x.At) == nil {
			kept[fmt.Sprintf("%d/%d", x.ScheduleID, x.Due.Unix())] = x
		}
	}
}

func allRuns() []runRow {
	keptMu.Lock()
	defer keptMu.Unlock()
	out := make([]runRow, 0, len(kept))
	for _, x := range kept {
		out = append(out, x)
	}
	return out
}

// brokerWatch reads the broker's $SYS counters as its admin.
type brokerWatch struct {
	mu        sync.Mutex
	values    map[string]string
	first     map[string]float64
	firstAt   time.Time
	lastAt    time.Time
	connected bool
	err       string
}

func newBrokerWatch() *brokerWatch {
	return &brokerWatch{values: map[string]string{}, first: map[string]float64{}}
}

func (b *brokerWatch) run(ctx context.Context, c *Config) {
	// Wait for the password file.
	var pw []byte
	for ctx.Err() == nil {
		if data, err := os.ReadFile(c.AdminFile()); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			pw = data
			break
		}
		_ = sleep(ctx, time.Second)
	}
	opts := mqtt.NewClientOptions().AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", c.MQTTPort)).
		SetClientID("hb-load-watch").SetUsername("admin").SetPassword(strings.TrimSpace(string(pw))).
		SetAutoReconnect(true).SetConnectRetry(true).SetConnectRetryInterval(5 * time.Second)
	opts.SetOnConnectHandler(func(cl mqtt.Client) {
		b.mu.Lock()
		b.connected = true
		b.mu.Unlock()
		cl.Subscribe("$SYS/broker/#", 0, func(_ mqtt.Client, m mqtt.Message) {
			b.mu.Lock()
			defer b.mu.Unlock()
			v := string(m.Payload())
			b.values[m.Topic()] = v
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				if _, ok := b.first[m.Topic()]; !ok {
					b.first[m.Topic()] = f
					if b.firstAt.IsZero() {
						b.firstAt = time.Now()
					}
				}
			}
			b.lastAt = time.Now()
		})
	})
	cl := mqtt.NewClient(opts)
	if t := cl.Connect(); t.WaitTimeout(30*time.Second) && t.Error() != nil {
		b.mu.Lock()
		b.err = t.Error().Error()
		b.mu.Unlock()
	}
	<-ctx.Done()
	cl.Disconnect(250)
}

func (b *brokerWatch) summary() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]any{"connected": b.connected}
	if b.err != "" {
		out["error"] = b.err
	}
	span := b.lastAt.Sub(b.firstAt).Seconds()
	for _, k := range []string{"$SYS/broker/messages/received", "$SYS/broker/messages/sent", "$SYS/broker/publish/messages/received"} {
		if v, err := strconv.ParseFloat(b.values[k], 64); err == nil && span > 0 {
			out[strings.TrimPrefix(k, "$SYS/broker/")+"_per_s"] = (v - b.first[k]) / span
		}
	}
	for _, k := range []string{"$SYS/broker/clients/connected", "$SYS/broker/clients/maximum", "$SYS/broker/version"} {
		if v, ok := b.values[k]; ok {
			out[strings.TrimPrefix(k, "$SYS/broker/")] = v
		}
	}
	return out
}

// Report is the results file (results.json).
type Report struct {
	Scenario   string                       `json:"scenario"`
	Started    time.Time                    `json:"started"`
	Finished   time.Time                    `json:"finished"`
	Machine    map[string]any               `json:"machine"`
	Fleet      map[string]int               `json:"fleet"`
	Windows    []measure.Window             `json:"windows"`
	Checks     measure.Checks               `json:"checks"`
	WiFi       map[string]any               `json:"wifi_polling"`
	Inverters  map[string]any               `json:"inverter_polling"`
	Actions    map[string]measure.Dist      `json:"actions"`
	ActionsRaw map[string]any               `json:"actions_detail"`
	Schedules  map[string]any               `json:"schedules"`
	Telegram   faketg.Counters              `json:"telegram"`
	Resources  map[string]measure.Resources `json:"resources"`
	Database   map[string]any               `json:"database"`
	Broker     map[string]any               `json:"broker"`
	Events     map[string]any               `json:"events"`
	LogGroups  []measure.LogGroup           `json:"log_warn_error"`
	Panics     int                          `json:"panics"`
	Crashes    int                          `json:"bot_crashes"`
	People     []string                     `json:"people_problems"`
	Notes      []string                     `json:"notes"`
	Soak       map[string]any               `json:"soak,omitempty"`
}

func (r *run) win(name string) (measure.Window, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.windows {
		if w.Name == name {
			return w, true
		}
	}
	return measure.Window{}, false
}

func f2(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }

// report gathers every measurement and the checks of 8.2.
func (r *run) report(ctx context.Context, broker *brokerWatch) *Report {
	r.keepRuns(ctx)
	rep := &Report{Scenario: r.c.Scenario, Started: r.start, Finished: time.Now(),
		Machine: map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "go": runtime.Version(),
			"postgres": PGImage, "mosquitto": MQTTImage},
		Fleet: map[string]int{"inverters": len(r.world.Invs), "wifi_bot": len(r.world.Bot()), "wifi_samples": len(r.world.Wifis) - len(r.world.Bot()),
			"matter": r.fleet.Matter, "mqtt_added": len(r.mqtt), "mqtt_planned": len(r.fleet.MQTT)},
		Events: r.events, Telegram: r.tg.Counters(), Resources: map[string]measure.Resources{},
		People: r.chat.Problems(), Crashes: r.bot.Crashes(), Broker: broker.summary()}
	if commit, err := gitCommit(r.c.Repo); err == nil {
		rep.Machine["commit"] = commit
	}
	r.mu.Lock()
	rep.Windows = slices.Clone(r.windows)
	rep.Notes = slices.Clone(r.notes)
	r.mu.Unlock()
	samples := r.samp.Samples()
	for _, w := range rep.Windows {
		rep.Resources[w.Name] = measure.Summarize(samples, w)
	}
	_ = measure.WriteJSON(r.c.Out, "samples.json", samples)

	// Wi-Fi polling (8.1): the simulators' own counters.
	rep.WiFi = map[string]any{}
	wifiWin := func(w measure.Window, skip map[string]bool) (measure.Dist, float64) {
		var gaps []time.Duration
		reads := 0
		for _, x := range r.world.Bot() {
			if x.DBID == 0 || skip[x.Plan.Name] {
				continue
			}
			rs, _, _ := x.Sim.Stats().Snapshot()
			gaps = append(gaps, measure.Intervals(rs, w.From, w.To)...)
			reads += measure.Count(rs, w.From, w.To)
		}
		return measure.Of(gaps), float64(reads) / w.To.Sub(w.From).Seconds()
	}
	steady, hasSteady := r.win("steady")
	var wSteady measure.Dist
	if hasSteady {
		var rate float64
		wSteady, rate = wifiWin(steady, nil)
		rep.WiFi["steady"] = wSteady
		rep.WiFi["steady_reads_per_s"] = rate
	}
	// Inverters.
	rep.Inverters = map[string]any{}
	var invSteady measure.Dist
	if hasSteady {
		var gaps []time.Duration
		for _, i := range r.world.Invs {
			if i.Plan.Spec.Group == "foreign" {
				continue
			}
			gaps = append(gaps, measure.Intervals(i.Sim.Reads(), steady.From, steady.To)...)
		}
		invSteady = measure.Of(gaps)
		rep.Inverters["steady"] = invSteady
	}

	// Actions.
	rep.Actions = map[string]measure.Dist{}
	rep.ActionsRaw = map[string]any{}
	r.mu.Lock()
	acts := slices.Clone(r.actions)
	scheds := slices.Clone(r.scheds)
	r.mu.Unlock()
	twice, unseen, failed := 0, 0, 0
	byPhase := map[string][]time.Duration{}
	editByPhase := map[string][]time.Duration{}
	for _, a := range acts {
		if a.Twice {
			twice++
		}
		if a.AtDevice.IsZero() {
			unseen++
		} else {
			byPhase[a.Phase] = append(byPhase[a.Phase], a.AtDevice.Sub(a.Pressed))
		}
		if !a.Edited.IsZero() {
			editByPhase[a.Phase] = append(editByPhase[a.Phase], a.Edited.Sub(a.Pressed))
		}
		if a.Error != "" {
			failed++
		}
	}
	for p, ds := range byPhase {
		rep.Actions[p+"_to_device"] = measure.Of(ds)
	}
	for p, ds := range editByPhase {
		rep.Actions[p+"_to_answer"] = measure.Of(ds)
	}
	answers := map[string]int{}
	for _, a := range acts {
		answers[a.Answer]++
	}
	rep.ActionsRaw = map[string]any{"count": len(acts), "twice": twice, "not_seen_at_device": unseen, "no_answer": failed, "answers": answers}
	_ = measure.WriteJSON(r.c.Out, "actions.json", acts)

	// Schedules.
	runs := allRuns()
	runOf := map[int64][]runRow{}
	for _, x := range runs {
		runOf[x.ScheduleID] = append(runOf[x.ScheduleID], x)
	}
	type schedOut struct {
		*schedRec
		Status  string  `json:"status"`
		Text    string  `json:"text,omitempty"`
		LateS   float64 `json:"late_s"`
		Acts    int     `json:"acts_at_device"`
		DeviceS float64 `json:"device_late_s"`
	}
	var sout []schedOut
	byStatus := map[string]map[string]int{}
	var late []time.Duration
	lateOver := 0
	schedTwice := 0
	expectMiss := []string{}
	targetOf := map[string]*target{}
	for _, t := range r.schedTargets {
		targetOf[t.name] = t
	}
	for _, s := range scheds {
		o := schedOut{schedRec: s, Status: "none", DeviceS: -1}
		if rs := runOf[s.ID]; len(rs) > 0 {
			o.Status, o.Text = rs[0].Status, rs[0].Text
			o.LateS = rs[0].At.Sub(s.Due).Seconds()
		}
		if t := targetOf[s.Device]; t != nil {
			// Several schedules of one device may fall in the window: it
			// ran twice when the device got more than they ask for.
			from, to := s.Due.Add(-time.Second), s.Due.Add(6*time.Minute)
			times := r.seen(t, from, to)
			want := 0
			for _, x := range scheds {
				if x.Device == s.Device && !x.Due.Before(from) && x.Due.Before(to) {
					want++
				}
			}
			if len(times) > 0 {
				o.Acts = 1
				o.DeviceS = times[0].Sub(s.Due).Seconds()
				if len(times) > max(want, 1) {
					o.Acts = 2
				}
			}
		}
		if byStatus[s.Event] == nil {
			byStatus[s.Event] = map[string]int{}
		}
		byStatus[s.Event][o.Status]++
		// An MQTT schedule of E8 waits for the broker by design (a run when
		// it is back within the grace, else "missed"): not lateness.
		brokerWait := s.Event == "E8" && s.Kind == "mqtt"
		if !brokerWait && (o.Status == "ok" || o.Status == "failed" || o.Status == "no_answer") {
			d := time.Duration(o.LateS * float64(time.Second))
			if o.DeviceS >= 0 {
				d = time.Duration(o.DeviceS * float64(time.Second))
			}
			late = append(late, d)
			if d > 30*time.Second {
				lateOver++
			}
		}
		if o.Acts > 1 {
			schedTwice++
		}
		switch {
		case s.Expect == "run" && o.Status != "ok" && o.Status != "no_answer",
			s.Expect == "skip" && o.Status != "skipped",
			s.Expect == "unknown" && o.Status != "unknown":
			expectMiss = append(expectMiss, fmt.Sprintf("%s %s %s(%s): %s %s", s.Event, s.Device, s.Expect, s.Cond, o.Status, o.Text))
		}
		sout = append(sout, o)
	}
	var started int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM device_schedule_runs WHERE status = 'started'`).Scan(&started)
	rep.Schedules = map[string]any{"made": len(scheds), "by_event_status": byStatus, "lateness": measure.Of(late),
		"late_over_30s": lateOver, "twice_at_device": schedTwice, "left_started": started, "not_as_expected": expectMiss, "list": sout}

	// Database.
	rep.Database = r.dbStats(ctx)

	// The log.
	groups, panics, err := measure.ReadLog(r.bot.LogPath())
	if err != nil {
		r.note("read the bot's log: %v", err)
	}
	rep.LogGroups, rep.Panics = groups, panics

	// --- 8.2 ------------------------------------------------------------
	ch := &rep.Checks
	ch.Add("correctness", "no panic, no crash", "0", fmt.Sprintf("panics=%d crashes=%d", panics, rep.Crashes), panics == 0 && rep.Crashes == 0, "")
	ch.Add("correctness", "no action sent twice", "0", strconv.Itoa(twice), twice == 0, "")
	ch.Add("correctness", "no schedule run twice", "0", strconv.Itoa(schedTwice), schedTwice == 0, "")
	ch.Add("correctness", "no run left started", "0", strconv.Itoa(started), started == 0, "")
	if e1, ok := r.events["E1"].(map[string]any); ok {
		a := e1["loss_alerts"].(map[string]any)
		ch.Add("correctness", "no alert missing (E1, lenient)", "all", fmt.Sprintf("%v of %v", a["delivered"], a["expected"]),
			a["delivered"] == a["expected"], "")
	} else {
		ch.NA("correctness", "no alert missing (E1, lenient)", "all", "E1 did not run")
	}
	strictLost := r.unnotified(ctx)
	ch.Add("correctness", "every alert told eventually (after E9, strict)", "0 not told", fmt.Sprintf("%d inverter events not told", strictLost),
		strictLost == 0, "inverter events with notified=false since E9; the solar routine and charging after a told restore are journaled only by design")
	scr, _ := r.events["screens_opened"].(int)
	scrFail, _ := r.events["screens_failed"].(int)
	scrOut, _ := r.events["screens_in_outage"].(int)
	ch.Add("correctness", "every screen answered", "0 unanswered", fmt.Sprintf("%d of %d unanswered; %d chat steps failed", scrFail, scr, len(rep.People)),
		scrFail == 0 && len(rep.People) == 0, fmt.Sprintf("%d more opened while Telegram was down (E9) are not counted", scrOut))
	if e7, ok := r.events["E7"].(map[string]any); ok {
		if f, ok := e7["bad-flood"].(map[string]any); ok {
			ch.Add("correctness", "stored state is the last sent (E7 flood)", "equal",
				fmt.Sprintf("stored seq %v, last sent %v", f["stored_seq"], f["last_sent_seq"]), f["stored_is_last"] == true, "")
		}
	}
	ch.NA("correctness", "no unexplained warning", "every group explained", fmt.Sprintf("%d groups of warnings/errors in log_warn_error: review", len(groups)))
	ch.Add("schedules", "every run expected (ran / skipped / unknown)", "all", fmt.Sprintf("%d not as expected", len(expectMiss)), len(expectMiss) == 0,
		"E8 Wi-Fi schedules are expected to run (bottleneck 4)")

	if hasSteady {
		ch.Add("wifi", "steady p99 read interval", "<= 40 s", f2(wSteady.P99)+" s", wSteady.N > 0 && wSteady.P99 <= 40, wSteady.String())
		ch.Add("wifi", "steady max read interval", "<= 60 s", f2(wSteady.Max)+" s", wSteady.N > 0 && wSteady.Max <= 60, "")
	}
	if e3, ok := r.events["E3"].(map[string]any); ok {
		d := e3["healthy_intervals"].(measure.Dist)
		ch.Add("wifi", "E3 healthy devices p99 / max", "<= 40 s / <= 60 s", f2(d.P99)+" / "+f2(d.Max)+" s", d.N > 0 && d.P99 <= 40 && d.Max <= 60, "")
		wentOff := e3["offline_in_db_at_end"] == e3["devices"]
		ch.Add("wifi", "E3 back online within 2 min", "<= 120 s (+5 s tick)",
			fmt.Sprintf("%v s; %v of %v were offline in the database", e3["back_online_s"], e3["offline_in_db_at_end"], e3["devices"]),
			wentOff && e3["back_online_s"] != nil && e3["back_online_s"].(float64) <= 125,
			"the bot marks a device offline after 3 failed reads, so the fault must last longer than that")
	}
	if cold, ok := r.events["cold_start"].(map[string]any); ok {
		d := cold["first_read"].(measure.Dist)
		ch.Add("wifi", "cold start reads every device", "<= 60 s", f2(d.Max)+" s", d.N > 0 && d.Max <= 60 && cold["first_read_missing"] == 0,
			fmt.Sprintf("all online after %v s", cold["all_online_s"]))
	}
	if hasSteady {
		ch.Add("inverters", "steady p99 read interval", "<= 12 s", f2(invSteady.P99)+" s", invSteady.N > 0 && invSteady.P99 <= 12, invSteady.String())
	}
	if e1, ok := r.events["E1"].(map[string]any); ok {
		d := e1["loss_alerts"].(map[string]any)["latency"].(measure.Dist)
		ch.Add("inverters", "alert latency (E1)", "<= 15 s", f2(d.Max)+" s max", d.N > 0 && d.Max <= 15, d.String())
	}
	for _, p := range []string{"people", "E6"} {
		d, ok := rep.Actions[p+"_to_device"]
		if !ok {
			ch.NA("actions", p+" button to device", "p95 <= 2 s, p99 <= 5 s", "no actions")
			continue
		}
		ch.Add("actions", p+" button to device", "p95 <= 2 s, p99 <= 5 s", f2(d.P95)+" / "+f2(d.P99)+" s", d.P95 <= 2 && d.P99 <= 5, d.String())
	}
	ld := measure.Of(late)
	if ld.N == 0 && r.c.Soak > 0 {
		ch.NA("schedules", "every run within 30 s of its time", "<= 30 s", "no schedule was due in the soak")
	} else {
		ch.Add("schedules", "every run within 30 s of its time", "<= 30 s", fmt.Sprintf("max %s s, %d over", f2(ld.Max), lateOver), ld.N > 0 && lateOver == 0, ld.String())
	}
	if hasSteady {
		res := rep.Resources["steady"]
		ch.Add("resources", "steady CPU average", "< 1 core", strconv.FormatFloat(res.CPUCoresAvg, 'f', 3, 64)+" cores ("+res.CPUSource+")", res.CPUCoresAvg < 1, "")
		ch.Add("resources", "pool wait time (steady)", "< 1% of the time", f2(res.PoolWaitFrac*100)+" %", res.PoolWaitFrac < 0.01, "")
		maxHeap, maxWait := 0.0, 0.0
		for name, x := range rep.Resources {
			maxHeap = max(maxHeap, x.HeapMaxMB)
			if name != "ramp" {
				maxWait = max(maxWait, x.PoolWaitMaxMs)
			}
		}
		ch.Add("resources", "heap", "< 300 MB", f2(maxHeap)+" MB", maxHeap < 300, "")
		ch.Add("resources", "no pool wait over 1 s outside the cold start", "< 1000 ms", f2(maxWait)+" ms (largest 5 s average)", maxWait < 1000,
			"pgxpool reports totals: the largest average wait per 5 s sample stands in for the single waits")
		base := res.GoroutinesMax
		var slow []string
		for _, w := range rep.Windows {
			if !strings.HasPrefix(w.Name, "E") {
				continue
			}
			after := measure.Summarize(samples, measure.Window{From: w.To.Add(time.Minute), To: w.To.Add(90 * time.Second)})
			if after.Samples > 0 && float64(after.GoroutinesMin) > float64(base)*1.2+20 {
				slow = append(slow, fmt.Sprintf("%s:%d", w.Name, after.GoroutinesMin))
			}
		}
		ch.Add("resources", "goroutines back to steady within a minute of each event", fmt.Sprintf("<= %d*1.2+20", base),
			fmt.Sprintf("%d events above: %v", len(slow), slow), len(slow) == 0, "")
	}
	if r.c.Soak > 0 {
		r.soakReport(rep, samples)
	} else {
		ch.NA("soak", "flat heap, goroutines, connections; /status not slower", "< 5%/h", "the soak (7.5) is not part of this scenario")
	}
	return rep
}

// unnotified counts the inverter events since E9 that were not told, less
// the kinds the bot journals only by design (poller.go).
func (r *run) unnotified(ctx context.Context) int {
	w, ok := r.win("E9")
	if !ok {
		return 0
	}
	var n int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM event_log WHERE category = 'inverter' AND NOT notified AND occurred_at >= $1
		AND type NOT IN ('charging_started', 'battery_full', 'pv_started', 'pv_stopped', 'battery_low', 'solar_found')`, w.From).Scan(&n)
	return n
}

func (r *run) dbStats(ctx context.Context) map[string]any {
	out := map[string]any{}
	sizes := map[string]int64{}
	rows, err := r.pool.Query(ctx, `SELECT relname, pg_total_relation_size(relid) FROM pg_stat_user_tables ORDER BY 2 DESC LIMIT 15`)
	if err == nil {
		for rows.Next() {
			var n string
			var s int64
			if rows.Scan(&n, &s) == nil {
				sizes[n] = s
			}
		}
		rows.Close()
	}
	out["table_bytes"] = sizes
	journal := map[string]int{}
	rows, err = r.pool.Query(ctx, `SELECT category || '/' || type, count(*) FROM event_log GROUP BY 1 ORDER BY 2 DESC`)
	if err == nil {
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				journal[k] = n
			}
		}
		rows.Close()
	}
	out["journal_by_type"] = journal
	type stmt struct {
		Query  string  `json:"query"`
		Calls  int64   `json:"calls"`
		MeanMs float64 `json:"mean_ms"`
		MaxMs  float64 `json:"max_ms"`
	}
	var slow []stmt
	rows, err = r.pool.Query(ctx, `SELECT left(regexp_replace(query, '\s+', ' ', 'g'), 200), calls, mean_exec_time, max_exec_time
		FROM pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = 'homebot')
		ORDER BY mean_exec_time * calls DESC LIMIT 12`)
	if err == nil {
		for rows.Next() {
			var s stmt
			if rows.Scan(&s.Query, &s.Calls, &s.MeanMs, &s.MaxMs) == nil {
				slow = append(slow, s)
			}
		}
		rows.Close()
	} else {
		out["statements_error"] = err.Error()
	}
	out["top_statements_by_total_time"] = slow
	if s, ok := r.events["steady_db"]; ok {
		out["steady"] = s
	}
	return out
}

func gitCommit(dir string) (string, error) {
	b, err := runOut(dir, "git", "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	if d, _ := runOut(dir, "git", "status", "--porcelain"); d != "" {
		b += " (modified)"
	}
	return b, nil
}

// write writes results.json and summary.txt.
func (r *run) write(rep *Report) error {
	if err := measure.WriteJSON(r.c.Out, "results.json", rep); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Load test %s: %s to %s (%s)\n", rep.Scenario, rep.Started.Format(time.RFC3339), rep.Finished.Format(time.RFC3339),
		rep.Finished.Sub(rep.Started).Round(time.Second))
	fmt.Fprintf(&b, "Machine: %v\nFleet: %v\n\n", rep.Machine, rep.Fleet)
	pass, fail, na := 0, 0, 0
	for _, c := range rep.Checks {
		switch c.Result {
		case "pass":
			pass++
		case "fail":
			fail++
		default:
			na++
		}
	}
	fmt.Fprintf(&b, "Checks of 8.2: %d pass, %d fail, %d not measured\n", pass, fail, na)
	for _, c := range rep.Checks {
		fmt.Fprintf(&b, "  [%-4s] %-10s %-52s target %-22s measured %s\n", c.Result, c.Group, c.Name, c.Target, c.Measured)
	}
	fmt.Fprintf(&b, "\nTelegram: calls %v, 429=%d, 400=%d, largest text %d, largest keyboard %d buttons, over limits: global %d chat %d text %d keyboard %d\n",
		rep.Telegram.Calls, rep.Telegram.TooMany, rep.Telegram.BadRequest, rep.Telegram.MaxText, rep.Telegram.MaxButtons,
		rep.Telegram.OverGlobal, rep.Telegram.OverChat, rep.Telegram.OverText, rep.Telegram.OverKeyboard)
	names := make([]string, 0, len(rep.Resources))
	for n := range rep.Resources {
		names = append(names, n)
	}
	sort.Strings(names)
	b.WriteString("\nResources by window:\n")
	for _, n := range names {
		x := rep.Resources[n]
		fmt.Fprintf(&b, "  %-7s cpu avg %.3f max %.3f cores, heap max %.1f MB, goroutines %d..%d, pool wait %.3f%%, acquired max %.0f/%.0f\n",
			n, x.CPUCoresAvg, x.CPUCoresMax, x.HeapMaxMB, x.GoroutinesMin, x.GoroutinesMax, x.PoolWaitFrac*100, x.PoolAcquiredMx, x.PoolMax)
	}
	fmt.Fprintf(&b, "\nWi-Fi polling: %v\nInverter polling: %v\nActions: %v\n", rep.WiFi, rep.Inverters, rep.Actions)
	fmt.Fprintf(&b, "Schedules: made %v, by event %v, lateness %v, not as expected %v\n",
		rep.Schedules["made"], rep.Schedules["by_event_status"], rep.Schedules["lateness"], rep.Schedules["not_as_expected"])
	b.WriteString("\nEvents:\n")
	ev := make([]string, 0, len(rep.Events))
	for k := range rep.Events {
		ev = append(ev, k)
	}
	sort.Strings(ev)
	for _, k := range ev {
		fmt.Fprintf(&b, "  %s: %v\n", k, rep.Events[k])
	}
	fmt.Fprintf(&b, "\nBroker: %v\n", rep.Broker)
	b.WriteString("\nLog groups at warn and above (count, message):\n")
	for _, g := range rep.LogGroups {
		fmt.Fprintf(&b, "  %5d %s %s\n", g.Count, g.Level, g.Msg)
	}
	if len(rep.People) > 0 {
		b.WriteString("\nPeople's steps that failed:\n")
		for _, p := range rep.People {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	if len(rep.Notes) > 0 {
		b.WriteString("\nNotes:\n")
		for _, n := range rep.Notes {
			fmt.Fprintf(&b, "  %s\n", n)
		}
	}
	return os.WriteFile(filepath.Join(r.c.Out, "summary.txt"), []byte(b.String()), 0o644)
}

func runOut(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}
