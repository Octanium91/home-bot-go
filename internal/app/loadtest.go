//go:build loadtest

package app

// The seams of the load test (docs/LOADTEST.md, 11.2), only in a build with
// the loadtest tag; loadtest_off.go is the release build. Everything comes
// from the environment:
//
//	HOMEBOT_TELEGRAM_API   the Bot API address (the stand-in), e.g. http://127.0.0.1:18090
//	HOMEBOT_DEBUG_ADDR     the debug listener (loopback only), e.g. 127.0.0.1:18082
//	HOMEBOT_SCAN_NETS      the networks a search looks at, comma separated (e.g. 127.77.0.0/24)
//	HOMEBOT_SCAN_MDNS      where mDNS queries go instead of the multicast group (host:port)
//	HOMEBOT_SCAN_WEB_PORT  the port of the sweep of web hosts
//	HOMEBOT_YEELIGHT_SEARCH where the Yeelight search goes instead of its multicast group
//	HOMEBOT_MIIO_HELLO     where the miIO hello goes instead of the limited broadcast (an IPv4 address)
//	HOMEBOT_MIIO_SPEC      the stand-in for miot-spec.org (base URL)

import (
	"expvar"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/miio"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/scan"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/yeelight"
)

func init() {
	if u := telegramServer(); u != "" {
		telegramAPI = u
	}
}

func telegramServer() string {
	return strings.TrimRight(strings.TrimSpace(os.Getenv("HOMEBOT_TELEGRAM_API")), "/")
}

var (
	debugOnce sync.Once
	debugPool atomic.Pointer[pgxpool.Pool]
	started   = time.Now()
)

// debugListener serves net/http/pprof and expvar on HOMEBOT_DEBUG_ADDR,
// which must be a loopback address, with the pool of the current run of the
// bot published as "pgxpool" and the goroutines as "goroutines". It starts
// once; later runs of the bot (a restart from the settings) only swap the
// pool.
func debugListener(pool *pgxpool.Pool, logger *slog.Logger) {
	debugPool.Store(pool)
	addr := strings.TrimSpace(os.Getenv("HOMEBOT_DEBUG_ADDR"))
	if addr == "" {
		return
	}
	debugOnce.Do(func() {
		host, _, err := net.SplitHostPort(addr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			logger.Warn("loadtest: the debug listener must be a loopback address", "addr", addr)
			return
		}
		expvar.Publish("goroutines", expvar.Func(func() any { return runtime.NumGoroutine() }))
		expvar.Publish("cpu_busy_s", expvar.Func(cpuBusy))
		expvar.Publish("uptime_s", expvar.Func(func() any { return time.Since(started).Seconds() }))
		expvar.Publish("pgxpool", expvar.Func(func() any {
			p := debugPool.Load()
			if p == nil {
				return nil
			}
			s := p.Stat()
			return map[string]any{
				"acquire_count":              s.AcquireCount(),
				"acquire_duration_ns":        s.AcquireDuration().Nanoseconds(),
				"acquired_conns":             s.AcquiredConns(),
				"canceled_acquire_count":     s.CanceledAcquireCount(),
				"constructing_conns":         s.ConstructingConns(),
				"empty_acquire_count":        s.EmptyAcquireCount(),
				"empty_acquire_wait_time_ns": s.EmptyAcquireWaitTime().Nanoseconds(),
				"idle_conns":                 s.IdleConns(),
				"max_conns":                  s.MaxConns(),
				"total_conns":                s.TotalConns(),
				"new_conns_count":            s.NewConnsCount(),
			}
		}))
		mux := http.NewServeMux()
		mux.Handle("/debug/vars", expvar.Handler())
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			logger.Warn("loadtest: the debug listener", "addr", addr, "err", err)
			return
		}
		logger.Info("loadtest: debug listener", "addr", ln.Addr().String())
		go func() { _ = http.Serve(ln, mux) }()
	})
}

// cpuBusy is the CPU time the process spent, as the Go runtime accounts it
// (all CPU classes but idle), in seconds.
func cpuBusy() any {
	ms := []metrics.Sample{{Name: "/cpu/classes/total:cpu-seconds"}, {Name: "/cpu/classes/idle:cpu-seconds"}}
	metrics.Read(ms)
	if ms[0].Value.Kind() != metrics.KindFloat64 || ms[1].Value.Kind() != metrics.KindFloat64 {
		return nil
	}
	return ms[0].Value.Float64() - ms[1].Value.Float64()
}

// scanOptions confines a search to the load test's network and stand-ins.
func scanOptions(o scan.Options) scan.Options {
	for _, s := range strings.Split(os.Getenv("HOMEBOT_SCAN_NETS"), ",") {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(s)); err == nil {
			o.Nets = append(o.Nets, n)
		}
	}
	var mdns *net.UDPAddr
	if a := strings.TrimSpace(os.Getenv("HOMEBOT_SCAN_MDNS")); a != "" {
		if ua, err := net.ResolveUDPAddr("udp4", a); err == nil {
			mdns = ua
		}
	}
	port, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("HOMEBOT_SCAN_WEB_PORT")))
	return scan.LoadtestOptions(o, mdns, port)
}

// tuneDrivers points the Yeelight search, the miIO hello and the MIoT spec
// at the load test's stand-ins.
func tuneDrivers(ds []devices.Driver) []devices.Driver {
	for _, d := range ds {
		switch d := d.(type) {
		case *yeelight.Driver:
			if a := strings.TrimSpace(os.Getenv("HOMEBOT_YEELIGHT_SEARCH")); a != "" {
				d.SetLoadtestSearch(a)
			}
		case *miio.Driver:
			spec := strings.TrimSpace(os.Getenv("HOMEBOT_MIIO_SPEC"))
			hello, _ := netip.ParseAddr(strings.TrimSpace(os.Getenv("HOMEBOT_MIIO_HELLO")))
			if spec != "" || hello.IsValid() {
				d.SetLoadtest(spec, hello)
			}
		}
	}
	return ds
}
