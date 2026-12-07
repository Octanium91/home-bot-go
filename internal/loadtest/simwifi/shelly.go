//go:build loadtest

package simwifi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// Shelly is a Shelly relay with power metering: Gen1 (GET /shelly,
// /status, /relay/N with basic auth) or Gen2+ (GET /shelly, POST /rpc with
// the SHA-256 digest auth of the Gen2 docs), as the driver in
// internal/devices/wifi/shelly speaks them.
//
// A read is GET /status (Gen1) or Shelly.GetStatus (Gen2); /shelly,
// Shelly.GetDeviceInfo and the 401 answers count as Other. The driver's Act
// reads the device first, so every action also counts one read.
type Shelly struct {
	*base
	gen     int
	id      string // Gen2 id; the MAC for Gen1
	mac     string // 12 upper-case hex digits
	model   string
	app     string // Gen2 app name
	fw      string
	host    string
	nonce   string
	baseW   float64
	relays  []shellyRelay
	service devices.Service
}

type shellyRelay struct {
	on bool
	wh float64 // energy so far, Wh
}

// NewShelly starts a Shelly. Variant "gen1" or "gen2" is one relay with a
// power meter; "gen1-2ch" and "gen2-2ch" have two.
func NewShelly(s Spec) (*Shelly, error) {
	sh := &Shelly{base: newBase(s, devices.BrandShelly)}
	channels := 1
	switch s.Variant {
	case "gen1", "gen1-2ch", "":
		sh.gen = 1
	case "gen2", "gen2-2ch":
		sh.gen = 2
	default:
		return nil, fmt.Errorf("simwifi: shelly variant %q", s.Variant)
	}
	if strings.HasSuffix(s.Variant, "-2ch") {
		channels = 2
	}
	lower := strings.ToLower(s.ID)
	if sh.gen == 2 && strings.HasPrefix(lower, "shelly") && strings.Contains(lower, "-") {
		sh.id = lower
		sh.mac = macOf(lower[strings.LastIndex(lower, "-")+1:])
	} else {
		sh.mac = macOf(s.ID)
	}
	switch {
	case sh.gen == 1 && channels == 1:
		sh.model, sh.fw = "SHSW-PM", "20230913-112003/v1.14.0-gcb84623"
	case sh.gen == 1:
		sh.model, sh.fw = "SHSW-25", "20230913-112003/v1.14.0-gcb84623"
	case channels == 1:
		sh.model, sh.app, sh.fw = "SNSW-001P16EU", "Plus1PM", "1.4.4"
	default:
		sh.model, sh.app, sh.fw = "SNSW-102P16EU", "Plus2PM", "1.4.4"
	}
	if sh.gen == 1 {
		sh.id = sh.mac
	} else if sh.id == "" {
		sh.id = "shelly" + strings.ToLower(sh.app) + "-" + strings.ToLower(sh.mac)
	}
	seed := seedOf(s.Name)
	sh.baseW = float64(20 + seed%80)
	sh.nonce = strconv.FormatUint(seed&0xffffffff, 16)
	sh.relays = make([]shellyRelay, channels)
	for i := range sh.relays {
		sh.relays[i].wh = float64(1000 + seed%5000 + uint64(i)*100)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /shelly", sh.ident)
	if sh.gen == 1 {
		mux.HandleFunc("GET /status", sh.status1)
		mux.HandleFunc("GET /relay/{n}", sh.relay1)
	} else {
		mux.HandleFunc("POST /rpc", sh.rpc)
	}
	srv, err := simnet.ServeHTTP(s.listenAddr(portHTTP), sh.beh, gate(sh.beh, mux))
	if err != nil {
		return nil, err
	}
	sh.closer, sh.addr = srv, srv.Addr()
	sh.host, _, _ = net.SplitHostPort(sh.addr)
	port, _ := strconv.Atoi(sh.addr[strings.LastIndex(sh.addr, ":")+1:])
	ip, _ := netip.ParseAddr(sh.host)
	if sh.gen == 1 {
		sh.service = devices.Service{Type: "_http._tcp", Instance: "shelly1pm-" + sh.mac[6:], Host: "shelly1pm-" + sh.mac[6:] + ".local",
			Addr: ip, Port: port}
		if channels == 2 {
			sh.service.Instance = "shellyswitch25-" + sh.mac[6:]
			sh.service.Host = sh.service.Instance + ".local"
		}
	} else {
		sh.service = devices.Service{Type: "_shelly._tcp", Instance: "Shelly" + sh.app + "-" + sh.mac, Host: sh.id + ".local",
			Addr: ip, Port: port, TXT: map[string]string{"gen": "2", "app": sh.app, "ver": sh.fw}}
	}
	return sh, nil
}

// MakerID is the Found.ID the driver derives: the MAC (Gen1, 12 upper-case
// hex digits) or the device id (Gen2, "shellyplus1pm-<mac>").
func (sh *Shelly) MakerID() string { return sh.id }

// Gen is the generation.
func (sh *Shelly) Gen() int { return sh.gen }

// Config is what a device seeded into the database stores.
func (sh *Shelly) Config() devices.Config {
	return devices.Config{Brand: devices.BrandShelly, ID: sh.id, Addr: sh.addr, Model: sh.model, Version: sh.fw,
		Extra: map[string]string{"gen": strconv.Itoa(sh.gen)}}
}

// Service is what an mDNS responder announces for it (the driver's
// Discover takes "_shelly._tcp" and "_http._tcp" with an instance starting
// with "shelly").
func (sh *Shelly) Service() devices.Service {
	s := sh.service
	if s.TXT != nil {
		t := make(map[string]string, len(s.TXT))
		for k, v := range s.TXT {
			t[k] = v
		}
		s.TXT = t
	}
	return s
}

func (sh *Shelly) ident(w http.ResponseWriter, _ *http.Request) {
	sh.stats.Other()
	auth := sh.Secret() != ""
	var b []byte
	if sh.gen == 1 {
		b, _ = json.Marshal(map[string]any{"type": sh.model, "mac": sh.mac, "auth": auth, "fw": sh.fw, "longid": 1,
			"num_outputs": len(sh.relays), "num_meters": len(sh.relays)})
	} else {
		b, _ = json.Marshal(map[string]any{"name": nil, "id": sh.id, "mac": sh.mac, "slot": 0, "model": sh.model, "gen": 2,
			"fw_id": "20241011-114455/" + sh.fw + "-g6d2a586", "ver": sh.fw, "app": sh.app, "auth_en": auth, "auth_domain": nil})
	}
	writeJSON(w, http.StatusOK, b)
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// readings advances one read and returns, per relay, the power and the
// energy, and the device temperature and the signal. Call with mu held.
func (sh *Shelly) readings() (power []float64, temp, rssi float64) {
	j := sh.tick()
	power = make([]float64, len(sh.relays))
	for i := range sh.relays {
		r := &sh.relays[i]
		if r.on {
			power[i] = round1(sh.baseW + float64(i)*5 + float64(j)/10)
			if sh.changing {
				r.wh += 1
			}
		}
	}
	return power, round1(40 + float64(j)/10), -60
}

// actName is the manifest's id of an action on relay i.
func (sh *Shelly) actName(key string, i int) string {
	if len(sh.relays) > 1 {
		return key + "_" + strconv.Itoa(i+1)
	}
	return key
}

// Gen1.

func (sh *Shelly) auth1(w http.ResponseWriter, r *http.Request) bool {
	pw := sh.Secret()
	if pw == "" {
		return true
	}
	u, p, ok := r.BasicAuth()
	if ok && u == "admin" && p == pw {
		return true
	}
	sh.stats.Other()
	w.Header().Set("WWW-Authenticate", `Basic realm="`+sh.service.Instance+`"`)
	w.WriteHeader(http.StatusUnauthorized)
	w.Write([]byte("401 Unauthorized"))
	return false
}

func (sh *Shelly) status1(w http.ResponseWriter, r *http.Request) {
	if !sh.auth1(w, r) {
		return
	}
	sh.stats.Read()
	sh.mu.Lock()
	power, temp, rssi := sh.readings()
	relays := make([]map[string]any, len(sh.relays))
	meters := make([]map[string]any, len(sh.relays))
	for i, rl := range sh.relays {
		relays[i] = map[string]any{"ison": rl.on, "has_timer": false, "timer_started": 0, "timer_duration": 0,
			"timer_remaining": 0, "overpower": false, "source": "http"}
		meters[i] = map[string]any{"power": power[i], "overpower": 0, "is_valid": true, "timestamp": 0,
			"counters": []float64{0, 0, 0}, "total": math.Round(rl.wh * 60)}
	}
	reads := sh.reads
	sh.mu.Unlock()
	b, _ := json.Marshal(map[string]any{
		"wifi_sta": map[string]any{"connected": true, "ssid": "loadtest", "ip": sh.host, "rssi": rssi},
		"relays":   relays,
		"meters":   meters,
		"tmp":      map[string]any{"tC": temp, "tF": round1(temp*9/5 + 32), "is_valid": true},
		"uptime":   reads,
	})
	writeJSON(w, http.StatusOK, b)
}

func (sh *Shelly) relay1(w http.ResponseWriter, r *http.Request) {
	if !sh.auth1(w, r) {
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 0 || n >= len(sh.relays) {
		sh.stats.Other()
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("Not Found"))
		return
	}
	sh.mu.Lock()
	rl := &sh.relays[n]
	action := ""
	switch r.URL.Query().Get("turn") {
	case "on":
		rl.on, action = true, sh.actName("turn_on", n)
	case "off":
		rl.on, action = false, sh.actName("turn_off", n)
	case "toggle":
		rl.on, action = !rl.on, sh.actName("toggle", n)
	case "":
	default:
		sh.mu.Unlock()
		sh.stats.Other()
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("Bad turn!"))
		return
	}
	on := rl.on
	sh.mu.Unlock()
	if action != "" {
		sh.stats.Acted(action)
	} else {
		sh.stats.Other()
	}
	b, _ := json.Marshal(map[string]any{"ison": on, "has_timer": false, "timer_started": 0, "timer_duration": 0,
		"timer_remaining": 0, "overpower": false, "source": "http"})
	writeJSON(w, http.StatusOK, b)
}

// Gen2.

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// digestParams reads the fields of a Digest Authorization header.
func digestParams(h string) map[string]string {
	h = strings.TrimSpace(h)
	if len(h) < 7 || !strings.EqualFold(h[:7], "digest ") {
		return nil
	}
	rest := h[7:]
	out := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		k, v, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimLeft(v, " ")
		if strings.HasPrefix(v, `"`) {
			end := strings.Index(v[1:], `"`)
			if end < 0 {
				out[k] = v[1:]
				break
			}
			out[k], rest = v[1:1+end], v[2+end:]
		} else {
			val, after, _ := strings.Cut(v, ",")
			out[k], rest = strings.TrimSpace(val), after
		}
	}
	return out
}

// authorized2 checks the digest of the Gen2 Authentication doc.
func (sh *Shelly) authorized2(r *http.Request, pw string) bool {
	p := digestParams(r.Header.Get("Authorization"))
	if p == nil || p["username"] != "admin" || p["realm"] != sh.id || p["nonce"] != sh.nonce || p["uri"] != "/rpc" {
		return false
	}
	ha1 := sha("admin:" + sh.id + ":" + pw)
	ha2 := sha(r.Method + ":/rpc")
	return p["response"] == sha(ha1+":"+p["nonce"]+":"+p["nc"]+":"+p["cnonce"]+":auth:"+ha2)
}

func (sh *Shelly) rpc(w http.ResponseWriter, r *http.Request) {
	if pw := sh.Secret(); pw != "" && !sh.authorized2(r, pw) {
		sh.stats.Other()
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest qop="auth", realm=%q, nonce=%q, algorithm=SHA-256`, sh.id, sh.nonce))
		writeJSON(w, http.StatusUnauthorized, []byte(`{"code":401,"message":"Unauthorized"}`))
		return
	}
	var req struct {
		ID     any             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sh.stats.Other()
		writeJSON(w, http.StatusBadRequest, []byte(`{"code":-103,"message":"Bad request"}`))
		return
	}
	answer := func(result any) {
		b, _ := json.Marshal(map[string]any{"id": req.ID, "src": sh.id, "result": result})
		writeJSON(w, http.StatusOK, b)
	}
	fail := func(code int, msg string) {
		b, _ := json.Marshal(map[string]any{"id": req.ID, "src": sh.id, "error": map[string]any{"code": code, "message": msg}})
		writeJSON(w, http.StatusOK, b)
	}
	switch req.Method {
	case "Shelly.GetDeviceInfo":
		sh.stats.Other()
		answer(map[string]any{"name": nil, "id": sh.id, "mac": sh.mac, "slot": 0, "model": sh.model, "gen": 2,
			"fw_id": "20241011-114455/" + sh.fw + "-g6d2a586", "ver": sh.fw, "app": sh.app, "auth_en": sh.Secret() != "", "auth_domain": nil})
	case "Shelly.GetStatus":
		sh.stats.Read()
		answer(sh.status2())
	case "Switch.Set", "Switch.Toggle":
		var p struct {
			ID *int  `json:"id"`
			On *bool `json:"on"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ID == nil || *p.ID < 0 || *p.ID >= len(sh.relays) || req.Method == "Switch.Set" && p.On == nil {
			sh.stats.Other()
			fail(-103, "Invalid argument")
			return
		}
		sh.mu.Lock()
		rl := &sh.relays[*p.ID]
		was := rl.on
		action := sh.actName("toggle", *p.ID)
		if req.Method == "Switch.Set" {
			rl.on = *p.On
			action = sh.actName("turn_off", *p.ID)
			if *p.On {
				action = sh.actName("turn_on", *p.ID)
			}
		} else {
			rl.on = !rl.on
		}
		sh.mu.Unlock()
		sh.stats.Acted(action)
		answer(map[string]any{"was_on": was})
	default:
		sh.stats.Other()
		fail(404, "No handler for "+req.Method)
	}
}

func (sh *Shelly) status2() map[string]any {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	power, temp, rssi := sh.readings()
	st := map[string]any{
		"sys":     map[string]any{"mac": sh.mac, "restart_required": false, "uptime": sh.reads},
		"wifi":    map[string]any{"sta_ip": sh.host, "status": "got ip", "ssid": "loadtest", "rssi": rssi},
		"cloud":   map[string]any{"connected": false},
		"input:0": map[string]any{"id": 0, "state": false},
	}
	for i, rl := range sh.relays {
		st["switch:"+strconv.Itoa(i)] = map[string]any{
			"id": i, "source": "http", "output": rl.on, "apower": power[i], "voltage": 230.1,
			"current": math.Round(power[i]/230.1*1000) / 1000, "freq": 50,
			"aenergy":     map[string]any{"total": round1(rl.wh), "by_minute": []float64{0, 0, 0}, "minute_ts": 0},
			"temperature": map[string]any{"tC": temp, "tF": round1(temp*9/5 + 32)},
		}
	}
	return st
}
