package linkread

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// testReader opens the test servers given (loopback, any port) and nothing
// else that production refuses.
func testReader(servers ...*httptest.Server) *Reader {
	r := New()
	open := map[netip.AddrPort]bool{}
	for _, s := range servers {
		open[netip.MustParseAddrPort(s.Listener.Addr().String())] = true
	}
	r.allow = func(ap netip.AddrPort) bool {
		return open[ap] || (Allowed(ap.Addr()) && allowedPort(ap.Port()))
	}
	r.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return nil, errors.New("no DNS in tests")
	}
	return r
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func TestAllowed(t *testing.T) {
	for _, ip := range []string{
		"127.0.0.1", "127.8.9.10", "0.0.0.0", "0.1.2.3", "10.0.0.5", "172.16.0.1", "172.31.255.255", "192.168.1.10",
		"100.64.0.1", "100.127.255.254", "169.254.169.254", "224.0.0.251", "239.255.255.250", "255.255.255.255",
		"240.0.0.1", "192.0.2.7", "198.51.100.7", "203.0.113.7", "198.18.0.1", "192.0.0.8", "192.88.99.1",
		"::", "::1", "fc00::1", "fd12:3456:789a::1", "fe80::1", "fe80::1%eth0", "ff02::1", "ff05::c",
		"::ffff:127.0.0.1", "::ffff:192.168.1.10", "::ffff:10.0.0.5", "::ffff:169.254.169.254", "::192.168.1.10",
		"::7f00:1", "64:ff9b::c0a8:10a", "2002:c0a8:10a::1", "2001:db8::1", "2001::1", "fec0::1", "100::1",
	} {
		if Allowed(netip.MustParseAddr(ip)) {
			t.Errorf("%s is allowed", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "8.8.8.8", "172.15.0.1", "172.32.0.1", "100.63.0.1", "100.128.0.1",
		"2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		if !Allowed(netip.MustParseAddr(ip)) {
			t.Errorf("%s is refused", ip)
		}
	}
	if Allowed(netip.Addr{}) {
		t.Error("no address is allowed")
	}
}

func TestCheck(t *testing.T) {
	for _, raw := range []string{
		"", "example.com/a", "ftp://example.com/a", "file:///etc/passwd", "gopher://example.com/", "javascript:alert(1)",
		"data:text/html,hi", "http://user:secret@example.com/", "http://user@example.com/", "http://example.com:8080/",
		"https://example.com:22/", "http://localhost/", "http://LOCALHOST./", "http://router/", "http://printer.local/",
		"http://nas.lan/", "http://broker.home.arpa/", "http://app.internal/", "http://127.0.0.1/", "http://127.1/",
		"http://2130706433/", "http://0x7f000001/", "http://0x7f.0.0.1/", "http://017700000001/", "http://0/",
		"http://192.168.1.10/", "http://192.168.1.10:1883/", "http://10.0.0.5/status", "http://100.64.0.1/",
		"http://169.254.169.254/latest/meta-data/", "http://0.0.0.0/", "http://255.255.255.255/", "http://224.0.0.251/",
		"http://[::1]/", "http://[::]/", "http://[fe80::1]/", "http://[fe80::1%25eth0]/", "http://[fd00::1]/",
		"http://[::ffff:127.0.0.1]/", "http://[::ffff:192.168.1.10]/", "http://[::192.168.1.10]/", "http://[ff02::1]/",
		"http://[64:ff9b::c0a8:10a]/", "http://" + strings.Repeat("a", 2100) + ".example.com/", "http:///path", "http://",
	} {
		if u, err := Check(raw); !errors.Is(err, ErrBlocked) {
			t.Errorf("Check(%q) = %v, %v", raw, u, err)
		}
	}
	for _, raw := range []string{"https://example.com/a?b=c#d", "http://example.com", "https://example.com:443/", "http://example.com:80/",
		"https://пример.example/", "https://1.1.1.1/", "https://[2606:4700:4700::1111]/", " https://example.org/page "} {
		if _, err := Check(raw); err != nil {
			t.Errorf("Check(%q): %v", raw, err)
		}
	}
}

func TestReadPage(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "link reader") || r.Header.Get("Cookie") != "" {
			t.Errorf("headers = %v", r.Header)
		}
		if got := r.Header.Get("Accept-Language"); got != "uk,en;q=0.5" {
			t.Errorf("Accept-Language = %q", got)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><html><head><title> How to
 bake  bread </title><meta name="description" content="A short recipe.">
<style>p{color:red}</style><script>var hidden = "script text";</script></head>
<body><header>Site name</header><nav><a href="/">Home</a> <a href="/x">Menu entry</a></nav>
<article><h1>Bread</h1><p>Mix the  flour, the water and the salt.</p><ul><li>500 g flour</li><li>350 g water</li></ul>
<p hidden>secret line</p><p>`+strings.Repeat("Knead and wait. ", 40)+`</p></article>
<aside>Related: cakes</aside><footer>All rights reserved</footer></body></html>`)
	})
	page, err := testReader(s).Read(context.Background(), s.URL+"/bread", "uk", 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "How to bake bread" || page.Description != "A short recipe." || page.NeedsJS || page.Truncated ||
		page.URL != s.URL+"/bread" || page.Bytes == 0 {
		t.Errorf("page = %+v", page)
	}
	if !strings.HasPrefix(page.Text, "Bread\nMix the flour, the water and the salt.\n500 g flour\n350 g water\nKnead and wait.") {
		t.Errorf("text = %q", page.Text)
	}
	for _, not := range []string{"script text", "color:red", "Menu entry", "All rights", "Site name", "cakes", "secret line"} {
		if strings.Contains(page.Text, not) {
			t.Errorf("text has %q", not)
		}
	}

	// The text is cut at the limit asked for.
	short, err := testReader(s).Read(context.Background(), s.URL, "uk", 50)
	if err != nil || len([]rune(short.Text)) > 50 || !short.Truncated {
		t.Errorf("cut = %+v, %v", short, err)
	}
}

func TestReadCharsetAndPlainText(t *testing.T) {
	// "Привіт, світ" in windows-1251, named in the header, then in a meta.
	cp1251 := []byte{0xcf, 0xf0, 0xe8, 0xe2, 0xb3, 0xf2, 0x2c, 0x20, 0xf1, 0xe2, 0xb3, 0xf2}
	var mode atomic.Int32
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "text/html; charset=windows-1251")
			_, _ = w.Write(append(append([]byte("<html><body><p>"), cp1251...), []byte("</p></body></html>")...))
		case 1:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(append(append([]byte(`<html><head><meta charset="windows-1251"></head><body><p>`), cp1251...), []byte("</p></body></html>")...))
		case 2:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "line one\r\n\r\n  line   two  \n<b>not a tag</b>")
		}
	})
	r := testReader(s)
	for m := int32(0); m < 2; m++ {
		mode.Store(m)
		page, err := r.Read(context.Background(), s.URL, "", 0)
		if err != nil || page.Text != "Привіт, світ" {
			t.Errorf("charset mode %d: %+v, %v", m, page, err)
		}
	}
	mode.Store(2)
	page, err := r.Read(context.Background(), s.URL, "", 0)
	if err != nil || page.Text != "line one\nline two\n<b>not a tag</b>" || page.NeedsJS {
		t.Errorf("plain text = %+v, %v", page, err)
	}
}

func TestReadRefusesTypesAndStatuses(t *testing.T) {
	var ctype atomic.Value
	var status atomic.Int32
	status.Store(200)
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ctype.Load().(string))
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, "%PDF-1.7 or anything")
	})
	r := testReader(s)
	for _, ct := range []string{"application/pdf", "image/png", "application/octet-stream", "application/json", "video/mp4", ""} {
		ctype.Store(ct)
		if page, err := r.Read(context.Background(), s.URL, "", 0); !errors.Is(err, ErrType) || Reason(err) != "type" {
			t.Errorf("type %q: %+v, %v", ct, page, err)
		}
	}
	ctype.Store("text/html")
	for _, code := range []int{403, 404, 500} {
		status.Store(int32(code))
		if page, err := r.Read(context.Background(), s.URL, "", 0); !errors.Is(err, ErrStatus) || Reason(err) != "status" {
			t.Errorf("status %d: %+v, %v", code, page, err)
		}
	}
}

func TestReadBoundsTheBody(t *testing.T) {
	var sent atomic.Int64
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body><p>start of the page</p>")
		chunk := []byte("<p>" + strings.Repeat("filler text ", 1000) + "</p>\n")
		for i := 0; i < 2000; i++ { // about 24 MB
			n, err := w.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	page, err := testReader(s).Read(context.Background(), s.URL, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Bytes != MaxBody || !page.Truncated || len([]rune(page.Text)) > MaxText || !strings.HasPrefix(page.Text, "start of the page") {
		t.Errorf("page = %d bytes, truncated %v, %d runes", page.Bytes, page.Truncated, len([]rune(page.Text)))
	}
	if sent.Load() > 12<<20 {
		t.Errorf("the server sent %d bytes: the body was not left", sent.Load())
	}
}

func TestReadDetectsJavaScriptPages(t *testing.T) {
	article := "<p>" + strings.Repeat("A real sentence of the article. ", 30) + "</p>"
	for name, tc := range map[string]struct {
		html string
		js   bool
	}{
		"an empty application root": {`<html><head><title>App</title><meta property="og:description" content="The shop of examples.">
<script src="/static/app.js"></script></head><body><div id="root"></div></body></html>`, true},
		"a noscript notice": {`<html><head><script src="/a.js"></script></head><body><noscript>You need to enable JavaScript to run this app.</noscript>
<div id="app"><span>Loading…</span></div></body></html>`, true},
		"a visible notice":           {`<html><body><script>boot()</script><p>Please enable JavaScript to continue.</p><p>Thank you for your patience while the page loads.</p></body></html>`, true},
		"a short page with a script": {`<html><body><script>track()</script><p>Closed today.</p></body></html>`, true},
		"an article with scripts":    {`<html><head><script src="/a.js"></script></head><body><noscript>Enable JavaScript for comments.</noscript><article>` + article + `</article></body></html>`, false},
		"a short page, no scripts":   {`<html><body><p>Closed today.</p></body></html>`, false},
	} {
		s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, tc.html)
		})
		page, err := testReader(s).Read(context.Background(), s.URL, "", 0)
		if err != nil || page.NeedsJS != tc.js {
			t.Errorf("%s: NeedsJS = %v, want %v (%v) text %q", name, page != nil && page.NeedsJS, tc.js, err, page.Text)
		}
		if name == "an empty application root" && (page.Title != "App" || page.Description != "The shop of examples.") {
			t.Errorf("%s: what the head says is kept: %+v", name, page)
		}
	}
}

// A page of the internet must not lead the reader into the home's network.
func TestReadRefusesRedirectsIntoTheHome(t *testing.T) {
	var lanHits atomic.Int32
	lan := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		lanHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>the inverter's own page</body></html>")
	})
	var target atomic.Value
	public := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.Load().(string), http.StatusFound)
	})
	// Only the "public" server is open: the other one stands for a device
	// of the home, on another port of the loopback.
	r := testReader(public)
	for _, to := range []string{
		lan.URL + "/status", "http://192.168.1.10/", "http://192.168.1.10:1883/", "http://[::1]/", "http://[::ffff:10.0.0.5]/",
		"http://169.254.169.254/latest/", "http://localhost/", "http://router.lan/", "https://user:secret@example.com/",
		"ftp://example.com/file", "file:///etc/passwd",
	} {
		target.Store(to)
		page, err := r.Read(context.Background(), public.URL, "", 0)
		if !errors.Is(err, ErrBlocked) || Reason(err) != "blocked" {
			t.Errorf("redirect to %s: %+v, %v", to, page, err)
		}
	}
	if lanHits.Load() != 0 {
		t.Errorf("the device was reached %d times", lanHits.Load())
	}

	// Redirects to itself: a few are followed, not for ever.
	var hops atomic.Int32
	loop := serve(t, func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		http.Redirect(w, r, "/next", http.StatusFound)
	})
	if _, err := testReader(loop).Read(context.Background(), loop.URL, "", 0); !errors.Is(err, ErrRedirects) || hops.Load() > maxRedirects+1 {
		t.Errorf("a redirect loop: %v after %d requests", err, hops.Load())
	}

	// A redirect to another public page is followed.
	final := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body><p>the page itself</p></body></html>")
	})
	target.Store(final.URL + "/moved")
	page, err := testReader(public, final).Read(context.Background(), public.URL, "", 0)
	if err != nil || page.Text != "the page itself" || page.URL != final.URL+"/moved" {
		t.Errorf("a followed redirect = %+v, %v", page, err)
	}
}

// A name of the internet that resolves into the home (or to the machine
// itself) is refused when it is dialled, whatever the address looked like.
func TestReadRefusesNamesThatResolveIntoTheHome(t *testing.T) {
	var hits atomic.Int32
	device := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "the device")
	})
	deviceAddr := netip.MustParseAddrPort(device.Listener.Addr().String())
	for _, answer := range [][]string{
		{"127.0.0.1"}, {"192.168.1.10"}, {"10.0.0.5"}, {"100.64.0.1"}, {"169.254.169.254"}, {"::1"}, {"fd00::1"}, {"fe80::1"},
		{"::ffff:192.168.1.10"}, {"0.0.0.0"},
		// One public address does not make the others fine.
		{"1.1.1.1", "192.168.1.10"}, {"192.168.1.10", "1.1.1.1"},
		{},
	} {
		r := New()
		r.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "pages.example.com" {
				t.Errorf("resolved %q", host)
			}
			var out []netip.Addr
			for _, a := range answer {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
		page, err := r.Read(context.Background(), "http://pages.example.com/article", "", 0)
		if err == nil || (len(answer) > 0 && !errors.Is(err, ErrBlocked)) {
			t.Errorf("a name that resolves to %v: %+v, %v", answer, page, err)
		}
	}

	// The address that is dialled is checked once more (net.Dialer.Control):
	// here the check before the dial is made to pass, as a DNS answer that
	// changes between the two would, and the connection is still refused.
	r := New()
	r.lookup = func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{deviceAddr.Addr()}, nil }
	var asked atomic.Int32
	r.allow = func(netip.AddrPort) bool {
		return asked.Add(1) == 1 // the check before the dial passes, the one at the dial does not
	}
	if _, err := r.Read(context.Background(), "http://pages.example.com/", "", 0); !errors.Is(err, ErrBlocked) || asked.Load() < 2 {
		t.Errorf("the dialled address was not checked: %v after %d checks", err, asked.Load())
	}
	prod := New()
	for _, addr := range []string{"127.0.0.1:80", "192.168.1.10:443", "[::1]:80", "[::ffff:127.0.0.1]:80", "[fe80::1%eth0]:80",
		"1.1.1.1:8080", "1.1.1.1:22", deviceAddr.String(), "not an address"} {
		if err := prod.control("tcp", addr, nil); !errors.Is(err, ErrBlocked) {
			t.Errorf("control(%s) = %v", addr, err)
		}
	}
	for _, addr := range []string{"1.1.1.1:443", "[2606:4700:4700::1111]:80"} {
		if err := prod.control("tcp", addr, nil); err != nil {
			t.Errorf("control(%s) = %v", addr, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the device was reached %d times", hits.Load())
	}
}

// The production reader never opens the machine itself, even when asked
// for it plainly, nor uses a proxy of the environment.
func TestReadRefusesLiteralAddresses(t *testing.T) {
	var hits atomic.Int32
	device := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "the device")
	})
	t.Setenv("HTTP_PROXY", device.URL)
	t.Setenv("HTTPS_PROXY", device.URL)
	t.Setenv("ALL_PROXY", device.URL)
	r := New()
	r.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no DNS in tests") }
	u, _ := url.Parse(device.URL)
	for _, raw := range []string{
		device.URL, "http://127.0.0.1/", "http://localhost:" + u.Port() + "/", "http://[::1]:" + u.Port() + "/",
		"http://192.168.1.10/", "http://192.168.1.10:8080/", "http://10.0.0.5/", "http://[fd00::1]/",
		"http://[::ffff:127.0.0.1]:" + u.Port() + "/", "http://0.0.0.0:" + u.Port() + "/", "http://2130706433/",
		"file:///etc/passwd", "ftp://example.com/", "http://user:secret@example.com/",
	} {
		if page, err := r.Read(context.Background(), raw, "", 0); !errors.Is(err, ErrBlocked) {
			t.Errorf("Read(%s) = %+v, %v", raw, page, err)
		}
	}
	// A public name goes to the resolver, not to the proxy.
	if _, err := r.Read(context.Background(), "http://pages.example.com/", "", 0); err == nil || errors.Is(err, ErrBlocked) {
		t.Errorf("a public name without DNS: %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("the device (or the proxy) was reached %d times", hits.Load())
	}
}

func TestReason(t *testing.T) {
	for want, err := range map[string]error{
		"blocked": fmt.Errorf("x: %w", ErrBlocked), "type": ErrType, "status": ErrStatus,
		"timeout": context.DeadlineExceeded, "failed": errors.New("connection reset"), "failed ": ErrRedirects,
	} {
		if got := Reason(err); got != strings.TrimSpace(want) {
			t.Errorf("Reason(%v) = %q", err, got)
		}
	}
}
