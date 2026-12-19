// Package linkread opens a web page a person of the home sent to the
// assistant and returns its title and main text.
//
// The bot runs on the home's server, next to the inverter, the MQTT broker
// and the Wi-Fi devices, usually on the host's network. A link is text
// somebody typed or forwarded, so it is never trusted to point at the
// internet: the reader opens public addresses only (Allowed), and checks the
// address that is really dialled (net.Dialer.Control), after the name was
// resolved, so a name that resolves to the home's network, a redirect into
// it or a DNS answer that changes between the check and the connection all
// fail the same way. Only http and https on their own ports, no name and
// password in the address, no proxy of the environment, a few redirects,
// each checked again, a short timeout and a bounded body.
//
// The page is read in Go (golang.org/x/net/html): no scripts run. A page
// that draws itself with JavaScript therefore has almost no text; Read
// tells so (Page.NeedsJS) instead of returning the empty shell.
package linkread

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html/charset"
)

// The bounds of one page.
const (
	// Timeout bounds a page with its redirects.
	Timeout = 10 * time.Second
	// MaxBody is how much of a page is downloaded; the rest is left.
	MaxBody = 2 << 20
	// MaxText is how many characters of the text are kept by default.
	MaxText = 8000
	// maxRedirects bounds the redirects followed.
	maxRedirects = 3
	// maxURLLen bounds the address.
	maxURLLen = 2000
	// userAgent names the reader to the sites, and nothing of the home.
	userAgent = "Mozilla/5.0 (compatible; home-bot link reader)"
)

// The reasons a page is not read (Reason).
var (
	// ErrBlocked: the address is not a public one (the home's network, the
	// machine itself, another scheme or port, a name and password).
	ErrBlocked = errors.New("linkread: the address is not a public web address")
	// ErrType: what the address returns is not a page of text.
	ErrType = errors.New("linkread: not a page of text")
	// ErrStatus: the site refused or does not have the page.
	ErrStatus = errors.New("linkread: the site did not return the page")
	// ErrRedirects: too many redirects.
	ErrRedirects = errors.New("linkread: too many redirects")
)

// Reason names why a page was not read, for a message and the log:
// "blocked", "type", "status", "timeout" or "failed".
func Reason(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, ErrBlocked):
		return "blocked"
	case errors.Is(err, ErrType):
		return "type"
	case errors.Is(err, ErrStatus):
		return "status"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "failed"
}

// Page is a page that was read.
type Page struct {
	// URL is the address the text came from, after the redirects.
	URL string
	// Title and Description are the page's own (the title, the
	// description of its head).
	Title, Description string
	// Text is the main text, at most the limit asked for; Truncated tells
	// that the page had more.
	Text      string
	Truncated bool
	// Bytes is how much was downloaded.
	Bytes int
	// NeedsJS tells that the page draws itself with JavaScript: what was
	// read is an empty shell, Text is not the content of the page.
	NeedsJS bool
}

// Reader opens pages. The zero value is not usable: New.
type Reader struct {
	client *http.Client
	// lookup resolves a name; allow tells whether an address may be
	// dialled. Both are replaced in tests, which have no internet.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	allow  func(netip.AddrPort) bool
}

// New creates a Reader that opens public addresses only.
func New() *Reader {
	r := &Reader{
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		allow: func(ap netip.AddrPort) bool { return Allowed(ap.Addr()) && allowedPort(ap.Port()) },
	}
	transport := &http.Transport{
		// No proxy of the environment: the bot itself opens the page.
		Proxy:                  nil,
		DialContext:            r.dial,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    Timeout,
		ResponseHeaderTimeout:  Timeout,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConns:           2,
		IdleConnTimeout:        30 * time.Second,
	}
	r.client = &http.Client{
		Transport: transport,
		Timeout:   Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return ErrRedirects
			}
			return r.check(req.URL)
		},
	}
	return r
}

// dial connects to addr ("host:port" of the request). The name is resolved
// here and every address it has must be a public one; the connection goes
// to an address, not to the name, and control checks that address once
// more as it is dialled.
func (r *Reader) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else if addrs, err = r.lookup(ctx, host); err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("linkread: %s has no address", host)
	}
	pn, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("%w: port %q", ErrBlocked, port)
	}
	p := uint16(pn)
	for _, ip := range addrs {
		if !r.allow(netip.AddrPortFrom(ip.Unmap(), p)) {
			return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, ip)
		}
	}
	d := &net.Dialer{Timeout: Timeout, Control: r.control}
	var last error
	for _, ip := range addrs {
		conn, err := d.DialContext(ctx, network, netip.AddrPortFrom(ip.Unmap(), p).String())
		if err == nil {
			return conn, nil
		}
		last = err
		if errors.Is(err, ErrBlocked) || ctx.Err() != nil {
			break
		}
	}
	return nil, last
}

// control is net.Dialer.Control: the last word on the address that is
// really dialled.
func (r *Reader) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	if !r.allow(netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())) {
		return fmt.Errorf("%w: %s", ErrBlocked, ap.Addr())
	}
	return nil
}

// allowedPort tells whether a port is one of the web's.
func allowedPort(p uint16) bool { return p == 80 || p == 443 }

// blocked are the address ranges that are not the public internet.
var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",       // this network, the unspecified address
		"10.0.0.0/8",      // private
		"100.64.0.0/10",   // carrier-grade NAT
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local
		"172.16.0.0/12",   // private
		"192.0.0.0/24",    // protocol assignments
		"192.0.2.0/24",    // documentation
		"192.88.99.0/24",  // 6to4 relays
		"192.168.0.0/16",  // private
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved, the broadcast address
		"::/128",          // unspecified
		"::1/128",         // loopback
		"::/96",           // IPv4-compatible
		"64:ff9b::/96",    // NAT64
		"64:ff9b:1::/48",  // local NAT64
		"100::/64",        // discard
		"2001::/23",       // protocol assignments, Teredo
		"2001:db8::/32",   // documentation
		"2002::/16",       // 6to4
		"fc00::/7",        // unique local
		"fe80::/10",       // link-local
		"fec0::/10",       // site-local
		"ff00::/8",        // multicast
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// Allowed reports whether ip is an address of the public internet: not the
// machine itself, not a private, shared, link-local, multicast, reserved or
// documentation range, in IPv4 or IPv6, also when the IPv4 address is
// wrapped in an IPv6 one.
func Allowed(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// localNames are the endings of names that are never the internet.
var localNames = []string{".local", ".localhost", ".internal", ".lan", ".home", ".home.arpa", ".intranet", ".corp", ".localdomain"}

// Check tells whether the address may be opened at all, before anything is
// resolved or dialled: http or https, the scheme's own port, no name and
// password, a name with a dot that is not a local one, or a public IP.
// It returns the address in its normal form.
func Check(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxURLLen {
		return nil, fmt.Errorf("%w: empty or too long", ErrBlocked)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	if err := checkURL(u); err != nil {
		return nil, err
	}
	return u, nil
}

func checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrBlocked, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: a name or password in the address", ErrBlocked)
	}
	if u.Opaque != "" {
		return fmt.Errorf("%w: not an address of a page", ErrBlocked)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("%w: no host", ErrBlocked)
	}
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		return fmt.Errorf("%w: port %s", ErrBlocked, p)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !Allowed(ip) {
			return fmt.Errorf("%w: %s", ErrBlocked, ip)
		}
		return nil
	}
	// Not an IP in the usual form: a name. Numbers in other forms
	// ("2130706433", "0x7f.1", "017700000001") are names made of digits
	// that some resolvers read as addresses: refused.
	if !strings.Contains(host, ".") || host == "localhost" || numericHost(host) {
		return fmt.Errorf("%w: %s is not a public name", ErrBlocked, host)
	}
	for _, end := range localNames {
		if strings.HasSuffix(host, end) {
			return fmt.Errorf("%w: %s is a local name", ErrBlocked, host)
		}
	}
	return nil
}

// numericHost reports whether the last label of the name is a number
// (decimal, octal or hexadecimal): no public name ends with one.
func numericHost(host string) bool {
	last := host[strings.LastIndexByte(host, '.')+1:]
	if last == "" {
		return true
	}
	if strings.HasPrefix(last, "0x") {
		return true
	}
	for _, r := range last {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// check is Check for an address of a request (the redirects), with the
// test hook for the address of a literal IP.
func (r *Reader) check(u *url.URL) error {
	err := checkURL(u)
	if err == nil || r.allowsLiteral(u) {
		return nil
	}
	return err
}

// allowsLiteral lets a test server through: an http address of a literal
// IP and port the allow hook takes. In production allow takes only what
// checkURL takes, so this changes nothing there.
func (r *Reader) allowsLiteral(u *url.URL) bool {
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return false
	}
	port := uint64(80)
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		if port, err = strconv.ParseUint(p, 10, 16); err != nil {
			return false
		}
	}
	return r.allow(netip.AddrPortFrom(ip.Unmap(), uint16(port)))
}

// Read opens the page at raw and returns its text, at most maxText
// characters of it (MaxText when 0). lang is the language the reader
// prefers ("uk", "en"; "" for none). A page that needs JavaScript comes
// back with NeedsJS set and no error.
func (r *Reader) Read(ctx context.Context, raw, lang string, maxText int) (*Page, error) {
	if maxText <= 0 {
		maxText = MaxText
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || len(raw) > maxURLLen {
		return nil, fmt.Errorf("%w: not an address", ErrBlocked)
	}
	if err := r.check(u); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,text/plain;q=0.8")
	if lang != "" {
		req.Header.Set("Accept-Language", lang+",en;q=0.5")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrStatus, resp.StatusCode)
	}
	ctype := resp.Header.Get("Content-Type")
	media, _, _ := mime.ParseMediaType(ctype)
	plain := media == "text/plain"
	if !plain && media != "text/html" && media != "application/xhtml+xml" {
		return nil, fmt.Errorf("%w: %q", ErrType, media)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	if err != nil && len(body) == 0 {
		return nil, err
	}
	page := &Page{URL: resp.Request.URL.String(), Bytes: len(body)}
	if len(body) > MaxBody {
		body, page.Bytes, page.Truncated = body[:MaxBody], MaxBody, true
	}
	text, err := charset.NewReader(strings.NewReader(string(body)), ctype)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrType, err)
	}
	if plain {
		b, err := io.ReadAll(text)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrType, err)
		}
		page.Text = tidy(string(b))
	} else if err := extract(text, page); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrType, err)
	}
	if r := []rune(page.Text); len(r) > maxText {
		page.Text, page.Truncated = strings.TrimSpace(string(r[:maxText])), true
	}
	return page, nil
}
