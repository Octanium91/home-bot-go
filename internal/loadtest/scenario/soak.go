//go:build loadtest

package scenario

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/Octanium91/home-bot-go/internal/loadtest/measure"
)

// The soak (docs/LOADTEST.md, 7.5): the steady state for hours with E3 and
// E6 every SoakEvery, looking for growth: memory, goroutines, database
// connections, table sizes and the time /status takes.

// soakProbe is one look at what can grow, taken every soakProbeEvery.
type soakProbe struct {
	At         time.Time        `json:"at"`
	DBConns    int              `json:"db_connections"`
	TableBytes int64            `json:"table_bytes_total"`
	Tables     map[string]int64 `json:"table_bytes,omitempty"`
	Journal    int              `json:"event_log_rows"`
}

// statusTime is how long one /status of the owner took to answer.
type statusTime struct {
	At time.Time     `json:"at"`
	D  time.Duration `json:"d_ns"`
}

const soakProbeEvery = 10 * time.Minute

// soak runs the soak loop for c.Soak.
func (r *run) soak(ctx context.Context) error {
	c := r.c
	end := time.Now().Add(c.Soak)
	r.logf("soak for %s, E3 and E6 every %s", c.Soak, c.SoakEvery)
	pctx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	go func() {
		t := time.NewTicker(soakProbeEvery)
		defer t.Stop()
		for {
			r.probe(pctx)
			select {
			case <-pctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	hour := 0
	hourFrom := time.Now()
	round := 0
	for time.Now().Before(end) {
		next := time.Now().Add(c.SoakEvery)
		round++
		for _, ev := range []struct {
			name string
			fn   func(context.Context) error
		}{{"E3", r.e3}, {"E6", r.e6}} {
			name := fmt.Sprintf("soak-%s-%d", ev.name, round)
			r.logf("soak round %d: %s", round, ev.name)
			from := time.Now()
			err := ev.fn(ctx)
			r.window(name, from, time.Now())
			if err != nil {
				if ctx.Err() != nil {
					return err
				}
				r.note("%s: %v", name, err)
			}
			if !r.bot.Running() {
				r.note("the bot is not running after %s: started again", name)
				if err := r.bot.Start(); err != nil {
					return err
				}
				_ = r.bot.WaitDebug(ctx, 2*time.Minute)
			}
		}
		if next.After(end) {
			next = end
		}
		for time.Now().Before(next) {
			step := min(time.Until(next), time.Until(hourFrom.Add(time.Hour)))
			if err := sleep(ctx, max(step, time.Second)); err != nil {
				return err
			}
			if !time.Now().Before(hourFrom.Add(time.Hour)) {
				r.window(fmt.Sprintf("soak-h%d", hour), hourFrom, time.Now())
				r.logf("soak hour %d done", hour)
				hour++
				hourFrom = time.Now()
			}
		}
	}
	if time.Since(hourFrom) > 10*time.Minute {
		r.window(fmt.Sprintf("soak-h%d", hour), hourFrom, time.Now())
	}
	stopProbe()
	r.probe(ctx)
	return nil
}

func (r *run) probe(ctx context.Context) {
	p := soakProbe{At: time.Now(), Tables: map[string]int64{}}
	qctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The bot's connections: all of the database less the harness's own.
	if err := r.pool.QueryRow(qctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = 'homebot'`).Scan(&p.DBConns); err == nil {
		p.DBConns = max(0, p.DBConns-int(r.pool.Stat().TotalConns()))
	}
	rows, err := r.pool.Query(qctx, `SELECT relname, pg_total_relation_size(relid) FROM pg_stat_user_tables`)
	if err == nil {
		for rows.Next() {
			var n string
			var s int64
			if rows.Scan(&n, &s) == nil {
				p.Tables[n] = s
				p.TableBytes += s
			}
		}
		rows.Close()
	}
	_ = r.pool.QueryRow(qctx, `SELECT count(*) FROM event_log`).Scan(&p.Journal)
	r.mu.Lock()
	r.probes = append(r.probes, p)
	r.mu.Unlock()
}

// soakHour is what one hour of the soak looked like.
type soakHour struct {
	Name         string  `json:"name"`
	HeapAvgMB    float64 `json:"heap_alloc_avg_mb"`
	HeapMinMB    float64 `json:"heap_alloc_min_mb"`
	SysMaxMB     float64 `json:"sys_max_mb"`
	Goroutines   int     `json:"goroutines_min"`
	GoroutineAvg float64 `json:"goroutines_avg"`
	DBConnsMax   int     `json:"db_connections_max"`
	TableMB      float64 `json:"table_mb_at_end"`
	StatusP50    float64 `json:"status_p50_s"`
	StatusMax    float64 `json:"status_max_s"`
	CPUCoresAvg  float64 `json:"cpu_cores_avg"`
}

// soakReport adds the soak's hours and its checks.
func (r *run) soakReport(rep *Report, samples []measure.Sample) {
	r.mu.Lock()
	probes := append([]soakProbe(nil), r.probes...)
	status := append([]statusTime(nil), r.statusTimes...)
	r.mu.Unlock()
	var hours []soakHour
	for _, w := range rep.Windows {
		var n int
		if _, err := fmt.Sscanf(w.Name, "soak-h%d", &n); err != nil {
			continue
		}
		h := soakHour{Name: w.Name}
		var heapMin = math.MaxFloat64
		var heapSum, gorSum float64
		cnt := 0
		h.Goroutines = math.MaxInt
		for _, s := range samples {
			if !s.OK || s.At.Before(w.From) || s.At.After(w.To) {
				continue
			}
			mb := float64(s.HeapAlloc) / (1 << 20)
			heapSum += mb
			heapMin = min(heapMin, mb)
			gorSum += float64(s.Goroutines)
			h.Goroutines = min(h.Goroutines, s.Goroutines)
			h.SysMaxMB = max(h.SysMaxMB, float64(s.Sys)/(1<<20))
			cnt++
		}
		if cnt == 0 {
			continue
		}
		h.HeapAvgMB, h.HeapMinMB, h.GoroutineAvg = heapSum/float64(cnt), heapMin, gorSum/float64(cnt)
		h.CPUCoresAvg = measure.Summarize(samples, w).CPUCoresAvg
		for _, p := range probes {
			if !p.At.Before(w.From) && !p.At.After(w.To) {
				h.DBConnsMax = max(h.DBConnsMax, p.DBConns)
				h.TableMB = float64(p.TableBytes) / (1 << 20)
			}
		}
		var ds []time.Duration
		for _, st := range status {
			if !st.At.Before(w.From) && st.At.Before(w.To) {
				ds = append(ds, st.D)
			}
		}
		d := measure.Of(ds)
		h.StatusP50, h.StatusMax = d.P50, d.Max
		hours = append(hours, h)
	}
	rep.Soak = map[string]any{"hours": hours, "probes": probes}
	_ = measure.WriteJSON(r.c.Out, "status_times.json", status)

	ch := &rep.Checks
	if len(hours) < 3 {
		ch.NA("soak", "flat heap, goroutines, connections; /status not slower", "< 5%/h", fmt.Sprintf("only %d hours", len(hours)))
		return
	}
	// The first hour settles (caches, the pool); the growth is the slope of
	// the hourly values from the second hour on, per hour, against their
	// mean.
	after := hours[1:]
	growth := func(v func(soakHour) float64) float64 {
		n := float64(len(after))
		var sx, sy, sxx, sxy float64
		for i, h := range after {
			x, y := float64(i), v(h)
			sx, sy, sxx, sxy = sx+x, sy+y, sxx+x*x, sxy+x*y
		}
		den := n*sxx - sx*sx
		if den == 0 || sy == 0 {
			return 0
		}
		slope := (n*sxy - sx*sy) / den
		return slope / (sy / n) * 100
	}
	add := func(what string, g float64, detail string) {
		ch.Add("soak", what+" growth per hour (after the first)", "< 5 %/h", f2(g)+" %/h", g < 5, detail)
	}
	first, last := after[0], after[len(after)-1]
	add("heap (lowest of the hour)", growth(func(h soakHour) float64 { return h.HeapMinMB }),
		fmt.Sprintf("%s → %s MB", f2(first.HeapMinMB), f2(last.HeapMinMB)))
	add("goroutines (fewest of the hour)", growth(func(h soakHour) float64 { return float64(h.Goroutines) }),
		fmt.Sprintf("%d → %d", first.Goroutines, last.Goroutines))
	add("database connections", growth(func(h soakHour) float64 { return float64(h.DBConnsMax) }),
		fmt.Sprintf("%d → %d", first.DBConnsMax, last.DBConnsMax))
	add("/status median time", growth(func(h soakHour) float64 { return h.StatusP50 }),
		fmt.Sprintf("%s → %s s", f2(first.StatusP50), f2(last.StatusP50)))
	tg := growth(func(h soakHour) float64 { return h.TableMB })
	ch.NA("soak", "table size growth per hour", "reported", fmt.Sprintf("%s %%/h (%s → %s MB): history grows by design until the pruner's months",
		f2(tg), f2(first.TableMB), f2(last.TableMB)))
}
