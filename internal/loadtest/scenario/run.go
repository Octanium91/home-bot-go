//go:build loadtest

package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/loadtest/faketg"
	"github.com/Octanium91/home-bot-go/internal/loadtest/measure"
	"github.com/Octanium91/home-bot-go/internal/loadtest/plan"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simmqtt"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
	"github.com/Octanium91/home-bot-go/internal/repository/postgres"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// Mqtt is an own device with its simulator once added.
type Mqtt struct {
	Plan plan.MQTT
	Dev  *simmqtt.Device
	DBID int64
	Key  []byte
}

// actionRec is one action a person pressed.
type actionRec struct {
	Phase   string    `json:"phase"`
	By      int64     `json:"by"`
	Device  string    `json:"device"`
	Action  string    `json:"action"`
	Pressed time.Time `json:"pressed"`
	// AtDevice is when the device got it (zero: never seen).
	AtDevice time.Time `json:"at_device"`
	// Edited is when the bot showed the answer.
	Edited time.Time `json:"edited"`
	Answer string    `json:"answer,omitempty"`
	Error  string    `json:"error,omitempty"`
	// Twice: the device got it more than once.
	Twice bool `json:"twice,omitempty"`
}

// schedRec is a schedule the scenario made.
type schedRec struct {
	Event  string    `json:"event"`
	ID     int64     `json:"id"`
	Device string    `json:"device"`
	Kind   string    `json:"kind"` // wifi, mqtt
	Action string    `json:"action"`
	Due    time.Time `json:"due"`
	Cond   string    `json:"cond,omitempty"`
	// Expect is "run", "skip" or "" (either).
	Expect string `json:"expect,omitempty"`
}

// target is a device a person or a schedule can act on.
type target struct {
	name   string
	dbID   int64
	kind   string // wifi, mqtt
	action string
	wifi   *Wifi
	mqtt   *Mqtt
	mu     *sync.Mutex
}

// run is the state of one run.
type run struct {
	// tgDown are the Telegram outages of E9, [from, to); to is zero while
	// one lasts. Guarded by mu.
	tgDown [][2]time.Time
	c      *Config
	fleet  *plan.Fleet
	world  *World
	pool   *pgxpool.Pool
	repos  *domain.Repositories
	people *People
	tg     *faketg.Server
	chat   *chat
	bot    *Bot
	samp   *measure.Sampler
	start  time.Time
	logf   func(format string, args ...any)

	mqtt []*Mqtt

	mu      sync.Mutex
	windows []measure.Window
	actions []*actionRec
	scheds  []*schedRec
	events  map[string]any
	notes   []string
	// busy are devices an event holds (faulted): people leave them alone.
	busy map[string]bool

	peopleTargets []*target
	schedTargets  []*target

	// The soak's probes and the owner's /status times. Guarded by mu.
	probes      []soakProbe
	statusTimes []statusTime
}

func (r *run) window(name string, from, to time.Time) {
	r.mu.Lock()
	r.windows = append(r.windows, measure.Window{Name: name, From: from, To: to})
	r.mu.Unlock()
}

func (r *run) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.logf("note: %s", s)
	r.mu.Lock()
	r.notes = append(r.notes, s)
	r.mu.Unlock()
}

func (r *run) event(name string, v any) {
	r.mu.Lock()
	r.events[name] = v
	r.mu.Unlock()
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Run runs the scenario end to end and writes the results to c.Out.
func Run(ctx context.Context, c *Config) (err error) {
	for _, d := range []string{c.Work, c.Out, filepath.Join(c.Work, "bot")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	progress, err := os.Create(filepath.Join(c.Out, "progress.log"))
	if err != nil {
		return err
	}
	defer progress.Close()
	lg := log.New(progress, "", log.LstdFlags|log.Lmicroseconds)
	r := &run{c: c, fleet: plan.Build(c.Scale), events: map[string]any{}, busy: map[string]bool{}}
	r.logf = func(format string, args ...any) {
		lg.Printf(format, args...)
		fmt.Printf("%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}

	r.logf("building the bot with the loadtest tag")
	bin, err := BuildBot(ctx, c)
	if err != nil {
		return err
	}
	r.logf("starting the containers %s and %s", PGContainer, MQTTContainer)
	if err := ContainersUp(ctx, c); err != nil {
		ContainersDown(context.Background())
		return err
	}
	defer func() {
		if !c.Keep {
			r.logf("removing the containers")
			if derr := ContainersDown(context.Background()); derr != nil {
				r.logf("remove the containers: %v", derr)
			}
		}
	}()

	r.pool, err = postgres.Connect(ctx, c.DSN())
	if err != nil {
		return err
	}
	defer r.pool.Close()
	if _, err := r.pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"); err != nil {
		r.note("pg_stat_statements is not available: %v", err)
	}

	r.logf("starting the simulators: %d inverters, %d Wi-Fi devices (%d search samples), %d Matter, %d own devices",
		len(r.fleet.Inverters), len(r.fleet.WiFi), 7, r.fleet.Matter, len(r.fleet.MQTT))
	r.world, err = StartWorld(r.fleet)
	if err != nil {
		return err
	}
	defer r.world.Close()

	r.logf("seeding the database")
	r.people, err = Seed(ctx, c, r.pool, r.world)
	if err != nil {
		return err
	}
	box, err := secret.Open(filepath.Join(c.Work, "bot", secret.KeyFile))
	if err != nil {
		return err
	}
	r.repos = postgres.NewRepositories(r.pool, postgres.WithSecrets(box))
	store, err := config.Open(filepath.Join(c.Work, "bot", "settings.json"))
	if err != nil {
		return err
	}
	if err := store.Update(func(s *config.Config) {
		s.DatabaseURL = c.DSN()
		s.DefaultTimezone = "UTC"
		s.LogLevel = "info"
		s.WebAddr = c.WebAddr
		// The inverter search of the wizard, should anybody start it,
		// stays on a loopback network that has nothing.
		s.ScanSubnets = []string{"127.88.0.0/30"}
	}); err != nil {
		return err
	}

	r.tg, err = faketg.New(c.TGAddr, c.TGDelay)
	if err != nil {
		return err
	}
	defer r.tg.Close()
	r.chat = newChat(r.tg)
	miioHello := r.world.Sample(devices.BrandXiaomi).Plan.Host
	r.bot = NewBot(c, bin, []string{
		"HOMEBOT_TELEGRAM_API=" + r.tg.URL(),
		"HOMEBOT_DEBUG_ADDR=" + c.DebugAddr,
		"HOMEBOT_SCAN_NETS=" + plan.ScanNet,
		"HOMEBOT_SCAN_MDNS=" + r.world.Responder.MDNSAddr(),
		"HOMEBOT_YEELIGHT_SEARCH=" + r.world.Responder.SSDPAddr(),
		"HOMEBOT_MIIO_HELLO=" + miioHello,
		"HOMEBOT_MIIO_SPEC=" + r.world.SpecURL,
		"MQTT_ADMIN_FILE=" + c.AdminFile(),
		"MQTT_PORT=" + strconv.Itoa(c.MQTTPort),
	})
	defer r.bot.Kill()

	sctx, stopSampling := context.WithCancel(ctx)
	defer stopSampling()
	r.samp = &measure.Sampler{URL: "http://" + c.DebugAddr + "/debug/vars", ProcCPU: func() float64 { return procCPU(r.bot.PID()) }}
	go r.samp.Run(sctx, 5*time.Second)
	bctx, stopBroker := context.WithCancel(ctx)
	defer stopBroker()
	broker := newBrokerWatch()
	go broker.run(bctx, c)

	r.start = time.Now()
	runErr := r.scenario(ctx)
	if runErr != nil {
		r.note("the scenario stopped early: %v", runErr)
	}
	r.stopMQTT()
	// A last sample, then the bot goes.
	time.Sleep(6 * time.Second)
	stopSampling()
	r.logf("writing the results to %s", c.Out)
	rep := r.report(context.Background(), broker)
	r.bot.Kill()
	if err := r.write(rep); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

func (r *run) stopMQTT() {
	for _, m := range r.mqtt {
		if m.Dev != nil {
			m.Dev.Close()
		}
	}
}

// scenario plays sections 7.2 to 7.4.
func (r *run) scenario(ctx context.Context) error {
	c := r.c
	// --- 7.2 Ramp-up ------------------------------------------------------
	rampFrom := time.Now()
	r.logf("ramp-up: cold start of the bot")
	if err := r.bot.Start(); err != nil {
		return err
	}
	if err := r.bot.WaitDebug(ctx, 2*time.Minute); err != nil {
		return err
	}
	cold := r.coldStart(ctx, rampFrom, 5*time.Minute)
	r.event("cold_start", cold)

	r.logf("ramp-up: the owner turns the devices on (the bundled broker)")
	off := r.bot.LogSize()
	if _, _, err := r.chat.press(ctx, plan.Owner, "dev:on", 30*time.Second, func(e faketg.Entry) bool {
		return strings.Contains(e.Text, "Devices are on") || strings.Contains(e.Text, "could not")
	}); err != nil {
		return fmt.Errorf("turn the devices on: %w", err)
	}
	if err := r.bot.WaitLog(ctx, off, "devices: connected to the broker", 2*time.Minute); err != nil {
		return fmt.Errorf("turn the devices on: %w", err)
	}

	r.logf("ramp-up: the owner adds %d own devices through the chat", len(r.fleet.MQTT))
	for i, m := range r.fleet.MQTT {
		key, pw, err := r.chat.addMQTT(ctx, plan.Owner, m.ID)
		if err != nil {
			r.chat.note("add MQTT %s: %v", m.ID, err)
			continue
		}
		k, err := devices.DecodeKey(key)
		if err != nil {
			r.chat.note("add MQTT %s: the key: %v", m.ID, err)
			continue
		}
		dev, err := simmqtt.Start(ctx, simmqtt.Spec{ID: m.ID, Class: simmqtt.Class(m.Class), Bad: simmqtt.Bad(m.Bad), Key: k,
			Password: pw, Broker: fmt.Sprintf("tcp://127.0.0.1:%d", c.MQTTPort), Seed: uint64(i + 1)})
		if err != nil {
			r.chat.note("start MQTT %s: %v", m.ID, err)
			continue
		}
		r.mqtt = append(r.mqtt, &Mqtt{Plan: m, Dev: dev, Key: k})
	}

	var tuyaNew []*Wifi
	r.logf("ramp-up: the owner adds the Wi-Fi sample by address")
	for _, x := range r.world.Bot() {
		if !x.Plan.Chat {
			continue
		}
		if x.Plan.Brand == devices.BrandTuya {
			tuyaNew = append(tuyaNew, x)
			continue
		}
		if text, err := r.chat.addByAddress(ctx, plan.Owner, x.Plan.Brand, x.Sim.Addr(), x.Plan.Secret); err != nil {
			r.chat.note("add %s by address: %v", x.Plan.Name, err)
		} else {
			_ = text
		}
	}
	if len(tuyaNew) > 0 {
		r.logf("ramp-up: the owner sends devices.json (%d new Tuya devices, keys of seeded ones)", len(tuyaNew))
		text, err := r.chat.tuyaImport(ctx, plan.Owner, r.devicesJSON(tuyaNew))
		if err != nil {
			r.chat.note("devices.json: %v", err)
		}
		r.event("tuya_import", map[string]any{"answer": text})
	}
	if err := r.loadIDs(ctx); err != nil {
		return err
	}
	if err := r.setHelpers(ctx); err != nil {
		r.note("helpers: %v", err)
	}

	r.logf("ramp-up: warm restart of the bot (killed and started)")
	r.bot.Kill()
	warmFrom := time.Now()
	if err := r.bot.Start(); err != nil {
		return err
	}
	if err := r.bot.WaitDebug(ctx, 2*time.Minute); err != nil {
		return err
	}
	r.event("warm_start", r.coldStart(ctx, warmFrom, 3*time.Minute))
	r.window("ramp", rampFrom, time.Now())
	r.targets(ctx)

	// --- 7.3 Steady state --------------------------------------------------
	r.logf("steady state for %s", c.Steady)
	stopPeople := r.startPeople(ctx)
	from := time.Now()
	xact0 := r.xacts(ctx)
	if err := sleep(ctx, c.Steady); err != nil {
		return err
	}
	to := time.Now()
	xact1 := r.xacts(ctx)
	r.window("steady", from, to)
	r.event("steady_db", map[string]any{"statements_per_s": float64(xact1-xact0) / to.Sub(from).Seconds()})

	if c.Soak > 0 {
		err := r.soak(ctx)
		stopPeople()
		return err
	}

	// --- 7.4 Events --------------------------------------------------------
	events := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"E1", r.e1}, {"E1b", r.e1b}, {"E2", r.e2}, {"E3", r.e3}, {"E4", r.e4}, {"E5", r.e5}, {"E6", r.e6},
		{"E7", r.e7}, {"E8", r.e8}, {"E9", r.e9}, {"E10", r.e10}, {"E11", r.e11}, {"E12", r.e12},
	}
	for _, ev := range events {
		if err := sleep(ctx, c.Quiet); err != nil {
			return err
		}
		r.logf("event %s", ev.name)
		from := time.Now()
		err := ev.fn(ctx)
		r.window(ev.name, from, time.Now())
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			r.note("%s: %v", ev.name, err)
		}
		// The bot must still run; an event that killed it is a finding.
		if !r.bot.Running() {
			r.note("the bot is not running after %s: started again", ev.name)
			if err := r.bot.Start(); err != nil {
				return err
			}
			_ = r.bot.WaitDebug(ctx, 2*time.Minute)
		}
	}
	if err := sleep(ctx, c.Quiet); err != nil {
		return err
	}
	stopPeople()
	return nil
}

// coldStart waits until every Wi-Fi device the bot has is registered and
// online, and measures how long, with the first read of each simulated
// device after from.
func (r *run) coldStart(ctx context.Context, from time.Time, limit time.Duration) map[string]any {
	out := map[string]any{}
	deadline := from.Add(limit)
	var total, ready int
	for {
		err := r.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE manifest IS NOT NULL AND online)
			FROM devices WHERE kind <> 'mqtt'`).Scan(&total, &ready)
		if err == nil && total > 0 && ready == total {
			out["all_online_s"] = time.Since(from).Seconds()
			break
		}
		if time.Now().After(deadline) {
			out["all_online_s"] = nil
			out["not_online"] = total - ready
			break
		}
		if sleep(ctx, time.Second) != nil {
			break
		}
	}
	var firsts []time.Duration
	var missing []string
	for _, x := range r.world.Bot() {
		reads, _, _ := x.Sim.Stats().Snapshot()
		i, _ := slices.BinarySearchFunc(reads, from, func(a, b time.Time) int { return a.Compare(b) })
		if i < len(reads) {
			firsts = append(firsts, reads[i].Sub(from))
		} else if x.DBID != 0 || !x.Plan.Chat {
			missing = append(missing, x.Plan.Name)
		}
	}
	d := measure.Of(firsts)
	out["devices"] = total
	out["first_read"] = d
	out["first_read_missing"] = len(missing)
	out["first_read_missing_names"] = missing
	samples := r.samp.Samples()
	peak := 0
	for _, s := range samples {
		if s.OK && s.At.After(from) {
			peak = max(peak, s.Goroutines)
		}
	}
	out["peak_goroutines"] = peak
	out["resources"] = measure.Summarize(samples, measure.Window{From: from, To: time.Now()})
	return out
}

// devicesJSON is tinytuya's devices.json of the new Tuya devices and of up
// to 20 seeded ones (their keys again).
func (r *run) devicesJSON(fresh []*Wifi) string {
	type entry struct {
		Name      string `json:"name"`
		ID        string `json:"id"`
		Key       string `json:"key"`
		Category  string `json:"category"`
		ProductID string `json:"product_id"`
		IP        string `json:"ip"`
		Version   string `json:"version"`
	}
	var list []entry
	add := func(x *Wifi) {
		cfg := x.Sim.Config()
		list = append(list, entry{Name: x.Plan.Name, ID: x.Plan.MakerID, Key: x.Plan.Secret, Category: cfg.Extra["category"],
			ProductID: cfg.Extra["product_id"], Version: x.Plan.Version})
	}
	for _, x := range fresh {
		add(x)
	}
	n := 0
	for _, x := range r.world.Bot() {
		if x.Plan.Brand == devices.BrandTuya && !x.Plan.Chat && n < 20 {
			add(x)
			n++
		}
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// loadIDs reads the database ids of the devices.
func (r *run) loadIDs(ctx context.Context) error {
	rows, err := r.pool.Query(ctx, `SELECT id, device_id, kind, coalesce(config->>'addr', '') FROM devices`)
	if err != nil {
		return err
	}
	ids := map[string]int64{}
	// A device added by its address may carry another maker id than the
	// simulator's (the probe learns less than a read): its address tells.
	byAddr := map[string]int64{}
	for rows.Next() {
		var id int64
		var did, kind, addr string
		if err := rows.Scan(&id, &did, &kind, &addr); err != nil {
			rows.Close()
			return err
		}
		ids[did] = id
		if addr != "" {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			byAddr[kind+"/"+host] = id
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for _, x := range r.world.Bot() {
		cfg := x.Sim.Config()
		if id, ok := ids[devices.WiFiDeviceID(cfg.Brand, cfg.ID)]; ok {
			x.DBID = id
		} else if id, ok := ids[devices.WiFiDeviceID(cfg.Brand, x.Sim.MakerID())]; ok {
			x.DBID = id
		} else if id, ok := byAddr[cfg.Brand+"/"+x.Plan.Host]; ok {
			x.DBID = id
		} else {
			missing = append(missing, fmt.Sprintf("%s (%s)", x.Plan.Name, devices.WiFiDeviceID(cfg.Brand, cfg.ID)))
		}
	}
	for _, m := range r.mqtt {
		m.DBID = ids[m.Plan.ID]
	}
	if len(missing) > 0 {
		var have []string
		for did := range ids {
			have = append(have, did)
		}
		slices.Sort(have)
		r.note("%d Wi-Fi devices are not in the bot's database after the ramp-up: %v; the database has %v", len(missing), missing, have)
	}
	return nil
}

// manifests returns the parameterless actions of every device (database id
// → action ids), the ones without confirmation first.
func (r *run) manifests(ctx context.Context) map[int64][]string {
	rows, err := r.pool.Query(ctx, `SELECT id, manifest FROM devices WHERE manifest IS NOT NULL`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var id int64
		var body []byte
		if rows.Scan(&id, &body) != nil {
			continue
		}
		m, err := devices.ParseManifest(body)
		if err != nil {
			continue
		}
		var plain, confirm []string
		for _, a := range m.Actions {
			if len(a.Params) > 0 {
				continue
			}
			if a.Confirm {
				confirm = append(confirm, a.ID)
			} else {
				plain = append(plain, a.ID)
			}
		}
		out[id] = append(plain, confirm...)
	}
	return out
}

// setHelpers lets the helper use every parameterless action (the hub reads
// it at the warm restart).
func (r *run) setHelpers(ctx context.Context) error {
	for id, acts := range r.manifests(ctx) {
		if len(acts) == 0 {
			continue
		}
		if err := r.repos.Devices.SetHelpers(ctx, id, acts); err != nil {
			return err
		}
	}
	return nil
}

// targets splits the devices with an action between the people (three in
// four) and the schedules (the rest), so a schedule's device gets no other
// action meanwhile.
func (r *run) targets(ctx context.Context) {
	acts := r.manifests(ctx)
	i := 0
	for _, x := range r.world.Bot() {
		a := acts[x.DBID]
		if x.DBID == 0 || len(a) == 0 {
			continue
		}
		t := &target{name: x.Plan.Name, dbID: x.DBID, kind: "wifi", action: pickAction(a), wifi: x, mu: &sync.Mutex{}}
		if i%4 == 3 {
			r.schedTargets = append(r.schedTargets, t)
		} else {
			r.peopleTargets = append(r.peopleTargets, t)
		}
		i++
	}
	j := 0
	for _, m := range r.mqtt {
		if m.Plan.Class != "relay" && m.Plan.Class != "boiler" || m.DBID == 0 {
			continue
		}
		action := "toggle"
		if m.Plan.Class == "boiler" {
			continue // its power action has a param
		}
		t := &target{name: m.Plan.ID, dbID: m.DBID, kind: "mqtt", action: action, mqtt: m, mu: &sync.Mutex{}}
		if j%2 == 1 {
			r.schedTargets = append(r.schedTargets, t)
		} else {
			r.peopleTargets = append(r.peopleTargets, t)
		}
		j++
	}
	r.logf("targets: %d for the people, %d for the schedules", len(r.peopleTargets), len(r.schedTargets))
}

// pickAction prefers a toggle, else the first action.
func pickAction(acts []string) string {
	for _, a := range acts {
		if a == "toggle" {
			return a
		}
	}
	return acts[0]
}

// act presses an action of t as person by and measures it: the button (and
// the confirmation or the choice when asked), the command at the device,
// the bot's answer.
func (r *run) act(ctx context.Context, phase string, by int64, t *target) *actionRec {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := &actionRec{Phase: phase, By: by, Device: t.name, Action: t.action}
	defer func() {
		r.mu.Lock()
		r.actions = append(r.actions, rec)
		r.mu.Unlock()
	}()
	mid := int(r.chat.mid.Add(1))
	data := fmt.Sprintf("dev:a:%d:%s", t.dbID, t.action)
	rec.Pressed = time.Now()
	since := r.tg.Seq()
	r.tg.Press(by, mid, data, "en")
	// In a burst the answers queue at Telegram's pace (a message a second
	// in a chat): they come, later.
	answerWait := 40 * time.Second
	if phase != "people" {
		answerWait = 3 * time.Minute
	}
	for step := 0; step < 4; step++ {
		e, err := r.chat.wait(ctx, since, by, answerWait, editOf(mid))
		if err != nil {
			rec.Error = "no answer: " + err.Error()
			break
		}
		since = e.Seq
		if b, ok := e.Find("dev:y:"); ok {
			rec.Pressed = time.Now()
			r.tg.Press(by, mid, b.Data, "en")
			continue
		}
		if b, ok := e.Find("dev:v:"); ok {
			r.tg.Press(by, mid, b.Data, "en")
			continue
		}
		if strings.HasPrefix(e.Text, "⏳") {
			continue
		}
		rec.Edited = e.At
		rec.Answer = firstLine(e.Text)
		break
	}
	// The command at the device.
	rec.AtDevice, rec.Twice = r.seenAt(t, rec.Pressed, rec.Pressed.Add(20*time.Second))
	return rec
}

// seenAt finds when the device got an action in [from, to), and whether it
// got more than one.
func (r *run) seenAt(t *target, from, to time.Time) (time.Time, bool) {
	times := r.seen(t, from, to)
	if len(times) == 0 {
		return time.Time{}, false
	}
	return times[0], len(times) > 1
}

// seen is every time the device got the target's action in [from, to).
func (r *run) seen(t *target, from, to time.Time) []time.Time {
	var times []time.Time
	switch t.kind {
	case "wifi":
		_, acts, _ := t.wifi.Sim.Stats().Snapshot()
		for _, a := range acts {
			if !a.At.Before(from) && a.At.Before(to) {
				times = append(times, a.At)
			}
		}
	case "mqtt":
		for _, cmd := range t.mqtt.Dev.Stats().Commands {
			if cmd.Action == t.action && cmd.Ignored == "" && !cmd.At.Before(from) && cmd.At.Before(to) {
				times = append(times, cmd.At)
			}
		}
	}
	return times
}

// startPeople runs the people at a human pace (7.3): the helper presses an
// action every 10 s, the owner opens /status, /devices and the schedules
// every minute, the viewer /status every minute. It returns the stop.
func (r *run) startPeople(ctx context.Context) func() {
	pctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		i := 0
		for {
			select {
			case <-pctx.Done():
				return
			case <-t.C:
			}
			if tg := r.pick(i); tg != nil {
				r.act(pctx, "people", plan.Helper, tg)
			}
			i++
		}
	})
	screen := func(from int64, what string, fn func() error) {
		start := time.Now()
		err := fn()
		if err == nil && from == plan.Owner && what == "/status" {
			r.mu.Lock()
			r.statusTimes = append(r.statusTimes, statusTime{At: start, D: time.Since(start)})
			r.mu.Unlock()
		}
		if err != nil && pctx.Err() == nil {
			r.mu.Lock()
			if r.overlapsOutage(start, time.Now()) {
				// Telegram was down: nobody could answer.
				n, _ := r.events["screens_in_outage"].(int)
				r.events["screens_in_outage"] = n + 1
				r.mu.Unlock()
			} else {
				r.events["screens_failed"] = r.screensFailed() + 1
				r.mu.Unlock()
				r.chat.note("%d %s: %v", from, what, err)
			}
		}
		r.mu.Lock()
		n, _ := r.events["screens_opened"].(int)
		r.events["screens_opened"] = n + 1
		r.mu.Unlock()
	}
	wg.Go(func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			screen(plan.Owner, "/status", func() error {
				_, err := r.chat.send(pctx, plan.Owner, "/status", 60*time.Second, func(e faketg.Entry) bool { return strings.Contains(e.Text, "Home ·") })
				return err
			})
			screen(plan.Owner, "/devices", func() error {
				_, err := r.chat.send(pctx, plan.Owner, "/devices", 60*time.Second, func(e faketg.Entry) bool { return strings.Contains(e.Text, "Devices of the home") })
				return err
			})
			screen(plan.Owner, "schedules", func() error {
				_, _, err := r.chat.press(pctx, plan.Owner, "sch:l", 60*time.Second, nil)
				return err
			})
			screen(plan.Viewer, "/status", func() error {
				_, err := r.chat.send(pctx, plan.Viewer, "/status", 60*time.Second, func(e faketg.Entry) bool { return strings.Contains(e.Text, "Home ·") })
				return err
			})
			select {
			case <-pctx.Done():
				return
			case <-t.C:
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// overlapsOutage reports whether [from, to) meets a Telegram outage. The
// caller holds mu.
func (r *run) overlapsOutage(from, to time.Time) bool {
	for _, o := range r.tgDown {
		end := o[1]
		if end.IsZero() {
			end = to
		}
		if from.Before(end) && to.After(o[0]) {
			return true
		}
	}
	return false
}

// outage marks the start (down) or the end of a Telegram outage.
func (r *run) outage(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if down {
		r.tgDown = append(r.tgDown, [2]time.Time{time.Now()})
		return
	}
	if n := len(r.tgDown); n > 0 && r.tgDown[n-1][1].IsZero() {
		r.tgDown[n-1][1] = time.Now()
	}
}

func (r *run) screensFailed() int {
	n, _ := r.events["screens_failed"].(int)
	return n
}

// pick returns the i-th device for the people, skipping the busy ones.
func (r *run) pick(i int) *target {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.peopleTargets)
	for k := 0; k < n; k++ {
		t := r.peopleTargets[(i+k)%n]
		if !r.busy[t.name] {
			return t
		}
	}
	return nil
}

func (r *run) setBusy(names []string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range names {
		if on {
			r.busy[n] = true
		} else {
			delete(r.busy, n)
		}
	}
}

// xacts is the number of transactions of the database so far.
func (r *run) xacts(ctx context.Context) int64 {
	var n int64
	_ = r.pool.QueryRow(ctx, `SELECT xact_commit + xact_rollback FROM pg_stat_database WHERE datname = 'homebot'`).Scan(&n)
	return n
}

// schedule makes a schedule of t due at due, with conditions.
func (r *run) schedule(ctx context.Context, event string, t *target, due time.Time, conds []domain.ScheduleCondition, expect string) error {
	due = due.UTC()
	s := &domain.DeviceSchedule{HomeID: r.people.Owner.ID, DeviceID: t.dbID, Action: t.action, Params: map[string]any{},
		Kind: domain.KindOnce, Spec: domain.ScheduleSpec{Date: due.Format("2006-01-02"), Times: []int{due.Hour()*60 + due.Minute()}},
		Conditions: conds, Enabled: true, Report: domain.ReportAll, CreatedBy: r.people.Owner.ID}
	if err := s.Validate(); err != nil {
		return err
	}
	if err := r.repos.DeviceSchedules.Create(ctx, s); err != nil {
		return err
	}
	cond := ""
	for _, c := range conds {
		cond += fmt.Sprintf("%s=%s%d ", c.Kind, c.Value, c.Number)
	}
	r.mu.Lock()
	r.scheds = append(r.scheds, &schedRec{Event: event, ID: s.ID, Device: t.name, Kind: t.kind, Action: t.action,
		Due: due.Truncate(time.Minute), Cond: strings.TrimSpace(cond), Expect: expect})
	r.mu.Unlock()
	return nil
}

// dropSchedules deletes the schedules made so far (a home keeps at most
// 30), keeping their runs in the records of the scenario.
func (r *run) dropSchedules(ctx context.Context) {
	list, err := r.repos.DeviceSchedules.List(ctx, r.people.Owner.ID)
	if err != nil {
		return
	}
	// Runs are deleted with their schedule: keep them first.
	r.keepRuns(ctx)
	for _, s := range list {
		_ = r.repos.DeviceSchedules.Delete(ctx, r.people.Owner.ID, s.ID)
	}
}

// nextMinute is the start of the minute at least lead ahead.
func nextMinute(lead time.Duration) time.Time {
	return time.Now().Add(lead).Truncate(time.Minute).Add(time.Minute)
}

func shuffled[T any](in []T, seed uint64) []T {
	out := slices.Clone(in)
	rr := rand.New(rand.NewPCG(seed, seed+1))
	rr.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// faultWiFi sets a fault on devices.
func faultWiFi(list []*Wifi, f simnet.Fault) {
	for _, x := range list {
		x.Sim.Behaviour().SetFault(f)
	}
}
