//go:build loadtest

// Package measure is the measuring side of the load test
// (docs/LOADTEST.md, 8): the sampler of the bot's debug listener, the
// distributions of intervals and latencies, the checks of 8.2 and the
// report (a JSON file and a short summary).
package measure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Dist is a distribution of durations, in seconds.
type Dist struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50_s"`
	P95 float64 `json:"p95_s"`
	P99 float64 `json:"p99_s"`
	Max float64 `json:"max_s"`
	Avg float64 `json:"avg_s"`
}

func (d Dist) String() string {
	if d.N == 0 {
		return "n=0"
	}
	return fmt.Sprintf("n=%d p50=%.2fs p95=%.2fs p99=%.2fs max=%.2fs", d.N, d.P50, d.P95, d.P99, d.Max)
}

// Of makes the distribution of ds.
func Of(ds []time.Duration) Dist {
	if len(ds) == 0 {
		return Dist{}
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	q := func(p float64) float64 {
		i := int(math.Ceil(p*float64(len(s)))) - 1
		return s[max(0, min(i, len(s)-1))].Seconds()
	}
	var sum time.Duration
	for _, d := range s {
		sum += d
	}
	return Dist{N: len(s), P50: q(0.50), P95: q(0.95), P99: q(0.99), Max: s[len(s)-1].Seconds(),
		Avg: (sum / time.Duration(len(s))).Seconds()}
}

// Intervals returns the gaps between consecutive reads whose later read is
// within [from, to).
func Intervals(reads []time.Time, from, to time.Time) []time.Duration {
	var out []time.Duration
	for i := 1; i < len(reads); i++ {
		if !reads[i].Before(from) && reads[i].Before(to) && !reads[i-1].Before(from.Add(-10*time.Minute)) {
			out = append(out, reads[i].Sub(reads[i-1]))
		}
	}
	return out
}

// Count returns how many times are within [from, to).
func Count(ts []time.Time, from, to time.Time) int {
	n := 0
	for _, t := range ts {
		if !t.Before(from) && t.Before(to) {
			n++
		}
	}
	return n
}

// Window is a phase or an event of the run.
type Window struct {
	Name string    `json:"name"`
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// Sample is one look at the bot's debug listener.
type Sample struct {
	At         time.Time          `json:"at"`
	OK         bool               `json:"ok"`
	HeapAlloc  uint64             `json:"heap_alloc"`
	HeapInuse  uint64             `json:"heap_inuse"`
	Sys        uint64             `json:"sys"`
	NumGC      uint32             `json:"num_gc"`
	PauseTotal uint64             `json:"pause_total_ns"`
	Goroutines int                `json:"goroutines"`
	CPUBusy    float64            `json:"cpu_busy_s"`
	ProcCPU    float64            `json:"proc_cpu_s"`
	Pool       map[string]float64 `json:"pool,omitempty"`
}

// Sampler samples the debug listener every period.
type Sampler struct {
	URL string
	// ProcCPU, when set, returns the CPU seconds of the bot process as the
	// operating system counts them.
	ProcCPU func() float64

	mu      sync.Mutex
	samples []Sample
}

// Run samples until ctx ends.
func (s *Sampler) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	client := &http.Client{Timeout: 3 * time.Second}
	for {
		s.once(ctx, client)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Sampler) once(ctx context.Context, client *http.Client) {
	sm := Sample{At: time.Now()}
	if s.ProcCPU != nil {
		sm.ProcCPU = s.ProcCPU()
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	resp, err := client.Do(req)
	if err == nil {
		var v struct {
			Mem struct {
				HeapAlloc, HeapInuse, Sys, PauseTotalNs uint64
				NumGC                                   uint32
			} `json:"memstats"`
			Goroutines int                `json:"goroutines"`
			CPU        float64            `json:"cpu_busy_s"`
			Pool       map[string]float64 `json:"pgxpool"`
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if json.Unmarshal(body, &v) == nil {
			sm.OK = true
			sm.HeapAlloc, sm.HeapInuse, sm.Sys, sm.PauseTotal, sm.NumGC = v.Mem.HeapAlloc, v.Mem.HeapInuse, v.Mem.Sys, v.Mem.PauseTotalNs, v.Mem.NumGC
			sm.Goroutines, sm.CPUBusy, sm.Pool = v.Goroutines, v.CPU, v.Pool
		}
	}
	s.mu.Lock()
	s.samples = append(s.samples, sm)
	s.mu.Unlock()
}

// Samples returns the samples so far.
func (s *Sampler) Samples() []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.samples)
}

// Resources sums up the samples of a window.
type Resources struct {
	Samples        int     `json:"samples"`
	CPUCoresAvg    float64 `json:"cpu_cores_avg"`
	CPUCoresMax    float64 `json:"cpu_cores_max"`
	CPUSource      string  `json:"cpu_source"`
	HeapMaxMB      float64 `json:"heap_alloc_max_mb"`
	HeapAvgMB      float64 `json:"heap_alloc_avg_mb"`
	SysMaxMB       float64 `json:"sys_max_mb"`
	GoroutinesMin  int     `json:"goroutines_min"`
	GoroutinesAvg  float64 `json:"goroutines_avg"`
	GoroutinesMax  int     `json:"goroutines_max"`
	GCPauseMs      float64 `json:"gc_pause_ms"`
	GCs            int     `json:"gcs"`
	PoolWaitFrac   float64 `json:"pool_wait_fraction"`
	PoolWaits      float64 `json:"pool_empty_acquires"`
	PoolWaitAvgMs  float64 `json:"pool_wait_avg_ms"`
	PoolWaitMaxMs  float64 `json:"pool_wait_interval_max_avg_ms"`
	PoolAcquiredMx float64 `json:"pool_acquired_max"`
	PoolMax        float64 `json:"pool_max_conns"`
}

// Summarize sums up the samples within w. The CPU is the operating
// system's count when there is one, else the Go runtime's estimate.
func Summarize(samples []Sample, w Window) Resources {
	var in []Sample
	for _, s := range samples {
		if s.OK && !s.At.Before(w.From) && !s.At.After(w.To) {
			in = append(in, s)
		}
	}
	r := Resources{Samples: len(in), GoroutinesMin: math.MaxInt}
	if len(in) == 0 {
		r.GoroutinesMin = 0
		return r
	}
	var heap, gor float64
	var cpuSum float64
	cpuOf := func(s Sample) float64 {
		if s.ProcCPU > 0 {
			r.CPUSource = "os"
			return s.ProcCPU
		}
		r.CPUSource = "go_runtime_estimate"
		return s.CPUBusy
	}
	for i, s := range in {
		heap += float64(s.HeapAlloc)
		gor += float64(s.Goroutines)
		r.HeapMaxMB = max(r.HeapMaxMB, float64(s.HeapAlloc)/(1<<20))
		r.SysMaxMB = max(r.SysMaxMB, float64(s.Sys)/(1<<20))
		r.GoroutinesMax = max(r.GoroutinesMax, s.Goroutines)
		r.GoroutinesMin = min(r.GoroutinesMin, s.Goroutines)
		r.PoolAcquiredMx = max(r.PoolAcquiredMx, s.Pool["acquired_conns"])
		r.PoolMax = max(r.PoolMax, s.Pool["max_conns"])
		if i == 0 {
			continue
		}
		p := in[i-1]
		dt := s.At.Sub(p.At).Seconds()
		if dt <= 0 {
			continue
		}
		dc := cpuOf(s) - cpuOf(p)
		// A restart of the bot starts its counter again: skip that step.
		if dc >= 0 {
			r.CPUCoresMax = max(r.CPUCoresMax, dc/dt)
			cpuSum += dc
		}
		dw := (s.Pool["empty_acquire_wait_time_ns"] - p.Pool["empty_acquire_wait_time_ns"]) / 1e6
		dn := s.Pool["empty_acquire_count"] - p.Pool["empty_acquire_count"]
		if dn > 0 && dw >= 0 {
			r.PoolWaitMaxMs = max(r.PoolWaitMaxMs, dw/dn)
		}
	}
	first, last := in[0], in[len(in)-1]
	span := last.At.Sub(first.At).Seconds()
	if span > 0 {
		r.CPUCoresAvg = cpuSum / span
		r.PoolWaitFrac = (last.Pool["empty_acquire_wait_time_ns"] - first.Pool["empty_acquire_wait_time_ns"]) / 1e9 / span
	}
	r.PoolWaits = last.Pool["empty_acquire_count"] - first.Pool["empty_acquire_count"]
	if r.PoolWaits > 0 {
		r.PoolWaitAvgMs = (last.Pool["empty_acquire_wait_time_ns"] - first.Pool["empty_acquire_wait_time_ns"]) / 1e6 / r.PoolWaits
	}
	r.HeapAvgMB = heap / float64(len(in)) / (1 << 20)
	r.GoroutinesAvg = gor / float64(len(in))
	r.GCPauseMs = float64(last.PauseTotal-first.PauseTotal) / 1e6
	r.GCs = int(last.NumGC - first.NumGC)
	return r
}

// Check is one line of 8.2.
type Check struct {
	Group    string `json:"group"`
	Name     string `json:"name"`
	Target   string `json:"target"`
	Measured string `json:"measured"`
	// Result is "pass", "fail" or "n/a" (not measured in this run).
	Result string `json:"result"`
	Note   string `json:"note,omitempty"`
}

// Checks collects the checks.
type Checks []Check

// Add adds a check that passes when ok.
func (c *Checks) Add(group, name, target, measured string, ok bool, note string) {
	r := "fail"
	if ok {
		r = "pass"
	}
	*c = append(*c, Check{Group: group, Name: name, Target: target, Measured: measured, Result: r, Note: note})
}

// NA adds a check that was not measured.
func (c *Checks) NA(group, name, target, why string) {
	*c = append(*c, Check{Group: group, Name: name, Target: target, Result: "n/a", Note: why})
}

// LogGroup is a group of the bot's log lines at warn and above.
type LogGroup struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Count int    `json:"count"`
	First string `json:"first"`
}

// ReadLog groups the lines of the bot's log (slog's text format) at warn
// and above by level and message; panics are a group of their own.
func ReadLog(path string) ([]LogGroup, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	groups := map[string]*LogGroup{}
	panics := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "panic:") || strings.Contains(line, "goroutine ") && strings.Contains(line, "[running]") {
			panics++
		}
		lvl := field(line, "level")
		if lvl != "WARN" && lvl != "ERROR" {
			continue
		}
		msg := field(line, "msg")
		k := lvl + " " + msg
		g := groups[k]
		if g == nil {
			first := line
			if len(first) > 400 {
				first = first[:400]
			}
			g = &LogGroup{Level: lvl, Msg: msg, First: first}
			groups[k] = g
		}
		g.Count++
	}
	out := make([]LogGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out, panics, nil
}

// field reads key=value or key="quoted value" of a slog text line.
func field(line, key string) string {
	i := strings.Index(line, " "+key+"=")
	if i < 0 {
		if !strings.HasPrefix(line, key+"=") {
			return ""
		}
		i = -1
	}
	rest := line[i+len(key)+2:]
	if strings.HasPrefix(rest, `"`) {
		var b strings.Builder
		for j := 1; j < len(rest); j++ {
			switch rest[j] {
			case '\\':
				if j+1 < len(rest) {
					j++
					b.WriteByte(rest[j])
				}
			case '"':
				return b.String()
			default:
				b.WriteByte(rest[j])
			}
		}
		return b.String()
	}
	if k := strings.IndexByte(rest, ' '); k >= 0 {
		return rest[:k]
	}
	return rest
}

// WriteJSON writes v to dir/name.
func WriteJSON(dir, name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), b, 0o644)
}
