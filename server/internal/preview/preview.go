// Package preview opens a running dev server (a port on 127.0.0.1) to the
// user's browser: each preview is a listener of its own, on its own port, that
// reverse-proxies to that one upstream port.
//
// A preview is always a different origin from the hub. The previewed page
// runs whatever scripts it likes (something Claude just wrote, or a
// dependency); under the hub's origin they could call the hub's API as the
// user. On another port they are cross-origin to the hub, whose API needs a
// custom header on writes and checks the Origin of websockets.
//
// A preview has its own authentication: the hub hands out a one-time ticket,
// the preview trades it for a cookie of its own (a random secret, valid for
// that preview only). The hub's login token is never accepted, and neither it
// nor any preview's cookie is passed on to the upstream.
package preview

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxOpen is how many previews may be open at once.
	MaxOpen = 8
	// TicketTTL is how long a ticket stays valid (it is also used up by its
	// first use).
	TicketTTL = 60 * time.Second
	// IdleTimeout closes a preview that has had no request for this long.
	IdleTimeout = 2 * time.Hour
	// MinPort is the lowest upstream port: privileged ports are system
	// services, never a dev server.
	MinPort = 1024
	// AuthPath is where a preview trades a ticket for its cookie.
	AuthPath = "/__hub_preview/auth"
	// CookiePrefix starts the name of every preview's cookie; the preview's
	// port follows. Cookies are shared by all ports of a host, so each
	// preview needs a name of its own.
	CookiePrefix = "hub_preview_"
	// dialTimeout bounds the check that something listens upstream.
	dialTimeout = time.Second
)

// Info describes an open preview to the page.
type Info struct {
	Port    int    `json:"port"`    // where the preview listens
	Target  int    `json:"target"`  // the upstream port on 127.0.0.1
	Session string `json:"session"` // the session it was opened for
	Origin  string `json:"origin"`  // http://<listen address>:<port>
	Opened  int64  `json:"opened"`  // unix ms
}

// Manager owns the open previews.
type Manager struct {
	// Host is the IP previews listen on: the hub's Tailscale address, or
	// 127.0.0.1 when the hub only listens on loopback. Never 0.0.0.0.
	Host string
	// Reserved reports the hub's own ports, which are never proxied.
	Reserved func(port int) bool
	// HubCookie is the name of the hub's login cookie, stripped from
	// everything a preview passes upstream.
	HubCookie string
	// Now is the clock (tests replace it).
	Now func() time.Time
	// OnChange is called with the new list after a preview opens or closes.
	OnChange func([]Info)
	upstream string // always 127.0.0.1

	mu      sync.Mutex
	open    map[int]*preview // by listen port
	tickets map[string]ticket
}

type ticket struct {
	port    int
	expires time.Time
}

// New makes a manager whose previews listen on host.
func New(host, hubCookie string, reserved func(int) bool) *Manager {
	if reserved == nil {
		reserved = func(int) bool { return false }
	}
	return &Manager{Host: host, HubCookie: hubCookie, Reserved: reserved, Now: time.Now, upstream: "127.0.0.1",
		open: map[int]*preview{}, tickets: map[string]ticket{}}
}

// preview is one open preview: a listener and the proxy behind it.
type preview struct {
	info     Info
	secret   string
	cookie   string
	srv      *http.Server
	ln       *trackListener
	lastUsed time.Time // guarded by Manager.mu
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system's randomness is gone: nothing safe to do
	}
	return hex.EncodeToString(b)
}

// loopbackOnly is whether previews listen on loopback (local development,
// the e2e): then they always take a free port.
func (m *Manager) loopbackOnly() bool {
	ip := net.ParseIP(m.Host)
	return ip == nil || ip.IsLoopback()
}

// checkTarget validates an upstream port; the caller holds m.mu.
func (m *Manager) checkTarget(port int) error {
	if port < MinPort || port > 65535 {
		return fmt.Errorf("只能预览 %d–65535 之间的端口", MinPort)
	}
	if m.Reserved(port) {
		return errors.New("这是 Claude Hub 自己的端口，不能预览")
	}
	if _, ok := m.open[port]; ok {
		return errors.New("这是另一个预览自己的端口，不能预览")
	}
	return nil
}

// Open starts a preview of 127.0.0.1:target for session, or returns the one
// already open for that port.
func (m *Manager) Open(session string, target int) (Info, error) {
	m.mu.Lock()
	if err := m.checkTarget(target); err != nil {
		m.mu.Unlock()
		return Info{}, err
	}
	if p := m.byTarget(target); p != nil {
		m.mu.Unlock()
		return p.info, nil
	}
	if len(m.open) >= MaxOpen {
		m.mu.Unlock()
		return Info{}, fmt.Errorf("最多同时开 %d 个预览，先关掉一个", MaxOpen)
	}
	m.mu.Unlock()

	// something must be listening there now
	c, err := net.DialTimeout("tcp", net.JoinHostPort(m.upstream, strconv.Itoa(target)), dialTimeout)
	if err != nil {
		return Info{}, fmt.Errorf("127.0.0.1:%d 上没有程序在监听", target)
	}
	c.Close()

	var ln net.Listener
	if !m.loopbackOnly() {
		// the same number as the upstream when it is free: dev servers that
		// build absolute URLs (hot reload) then still reach us
		ln, err = net.Listen("tcp", net.JoinHostPort(m.Host, strconv.Itoa(target)))
	}
	if ln == nil {
		ln, err = net.Listen("tcp", net.JoinHostPort(m.Host, "0"))
	}
	if err != nil {
		return Info{}, fmt.Errorf("开不了预览端口：%w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	m.mu.Lock()
	// checked again: another request may have opened one meanwhile
	err = m.checkTarget(target)
	if err == nil && m.byTarget(target) != nil {
		err = errors.New("这个端口刚被预览了")
	}
	if err == nil && len(m.open) >= MaxOpen {
		err = fmt.Errorf("最多同时开 %d 个预览，先关掉一个", MaxOpen)
	}
	if err == nil && (m.Reserved(port) || port == target && m.loopbackOnly()) {
		err = errors.New("没有合适的空闲端口")
	}
	if err != nil {
		m.mu.Unlock()
		ln.Close()
		return Info{}, err
	}
	now := m.Now()
	p := &preview{
		info: Info{Port: port, Target: target, Session: session,
			Origin: "http://" + net.JoinHostPort(m.Host, strconv.Itoa(port)), Opened: now.UnixMilli()},
		secret:   randHex(32),
		cookie:   CookiePrefix + strconv.Itoa(port),
		ln:       &trackListener{Listener: ln, conns: map[*trackConn]struct{}{}},
		lastUsed: now,
	}
	p.srv = &http.Server{Handler: m.handler(p), ReadHeaderTimeout: 10 * time.Second,
		ErrorLog: log.New(discard{}, "", 0)}
	m.open[port] = p
	list := m.listLocked()
	m.mu.Unlock()

	go p.srv.Serve(p.ln)
	log.Printf("preview :%d → 127.0.0.1:%d opened for %s", port, target, session)
	m.changed(list)
	return p.info, nil
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

func (m *Manager) byTarget(target int) *preview {
	for _, p := range m.open {
		if p.info.Target == target {
			return p
		}
	}
	return nil
}

func (m *Manager) listLocked() []Info {
	out := make([]Info, 0, len(m.open))
	for _, p := range m.open {
		out = append(out, p.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// List is the open previews, by port.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

// IsPreviewPort reports whether a preview listens on port.
func (m *Manager) IsPreviewPort(port int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.open[port]
	return ok
}

func (m *Manager) changed(list []Info) {
	if m.OnChange != nil {
		m.OnChange(list)
	}
}

// Ticket issues a one-time ticket for the preview on port and returns the
// URL that redeems it.
func (m *Manager) Ticket(port int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.open[port]
	if !ok {
		return "", errors.New("这个预览已经关了")
	}
	now := m.Now()
	for t, tk := range m.tickets {
		if !now.Before(tk.expires) {
			delete(m.tickets, t)
		}
	}
	t := randHex(24)
	m.tickets[t] = ticket{port: port, expires: now.Add(TicketTTL)}
	return p.info.Origin + AuthPath + "?t=" + t, nil
}

// redeem uses up a ticket; it is good only for the preview it was issued
// for, and only before it expires.
func (m *Manager) redeem(t string, port int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	tk, ok := m.tickets[t]
	if !ok {
		return false
	}
	delete(m.tickets, t) // one use, whatever the outcome
	return tk.port == port && m.Now().Before(tk.expires)
}

// touch records a request on the preview.
func (m *Manager) touch(p *preview) {
	m.mu.Lock()
	p.lastUsed = m.Now()
	m.mu.Unlock()
}

// Close closes the preview on port.
func (m *Manager) Close(port int) error {
	m.mu.Lock()
	p, ok := m.open[port]
	if !ok {
		m.mu.Unlock()
		return errors.New("这个预览已经关了")
	}
	m.closeLocked(p, "closed")
	list := m.listLocked()
	m.mu.Unlock()
	m.changed(list)
	return nil
}

// closeLocked stops listening and drops every connection, websockets
// included (http.Server.Close leaves hijacked ones alone).
func (m *Manager) closeLocked(p *preview, why string) {
	delete(m.open, p.info.Port)
	for t, tk := range m.tickets {
		if tk.port == p.info.Port {
			delete(m.tickets, t)
		}
	}
	p.srv.Close()
	p.ln.closeAll()
	log.Printf("preview :%d → 127.0.0.1:%d %s", p.info.Port, p.info.Target, why)
}

// closeWhere closes every preview for which drop is true.
func (m *Manager) closeWhere(drop func(p *preview) bool, why string) {
	m.mu.Lock()
	n := 0
	for _, p := range m.open {
		if drop(p) {
			m.closeLocked(p, why)
			n++
		}
	}
	list := m.listLocked()
	m.mu.Unlock()
	if n > 0 {
		m.changed(list)
	}
}

// Sweep closes previews idle for IdleTimeout and forgets expired tickets.
func (m *Manager) Sweep() {
	now := m.Now()
	m.closeWhere(func(p *preview) bool { return now.Sub(p.lastUsed) >= IdleTimeout }, "closed: idle")
	m.mu.Lock()
	for t, tk := range m.tickets {
		if !now.Before(tk.expires) {
			delete(m.tickets, t)
		}
	}
	m.mu.Unlock()
}

// Sessions closes the previews of sessions that are no longer in names.
func (m *Manager) Sessions(names []string) {
	live := map[string]bool{}
	for _, n := range names {
		live[n] = true
	}
	m.closeWhere(func(p *preview) bool { return !live[p.info.Session] }, "closed: its session ended")
}

// Renamed moves previews to a session's new name.
func (m *Manager) Renamed(old, name string) {
	m.mu.Lock()
	changed := false
	for _, p := range m.open {
		if p.info.Session == old {
			p.info.Session = name
			changed = true
		}
	}
	list := m.listLocked()
	m.mu.Unlock()
	if changed {
		m.changed(list)
	}
}

// CloseAll closes every preview (hub shutdown).
func (m *Manager) CloseAll() {
	m.closeWhere(func(*preview) bool { return true }, "closed: hub stopping")
}

// ---- the preview's own HTTP handler ----

const deniedPage = "<!doctype html><meta charset=utf-8><title>Claude Hub 预览</title><p>这个预览要从 Claude Hub 里打开：在会话的「🌐 预览」里点「打开」。</p>\n"

func (m *Manager) handler(p *preview) http.Handler {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(m.upstream, strconv.Itoa(p.info.Target))}
	upOrigin := target.Scheme + "://" + target.Host
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target) // Host becomes the upstream's own: dev servers check it
			pr.SetXForwarded()
			filterCookies(pr.Out.Header, m.HubCookie)
			// the page's own requests look same-origin to the upstream
			if o := pr.In.Header.Get("Origin"); o != "" && strings.EqualFold(o, p.info.Origin) {
				pr.Out.Header.Set("Origin", upOrigin)
			}
		},
		ModifyResponse: func(res *http.Response) error {
			filterSetCookies(res.Header, m.HubCookie)
			res.Header.Del("Clear-Site-Data") // would reach the hub's cookies too
			if loc := res.Header.Get("Location"); loc != "" {
				res.Header.Set("Location", rewriteLocation(loc, p.info.Target, p.info.Origin))
			}
			return nil
		},
		FlushInterval: -1, // hot reload and server-sent events stream at once
		ErrorLog:      log.New(discard{}, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><p>预览的程序（127.0.0.1:%d）没有响应：它可能停了。</p>\n", p.info.Target)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && !m.originOK(o) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if r.URL.Path == AuthPath {
			m.auth(w, r, p)
			return
		}
		if !hasSecret(r, p.cookie, p.secret) {
			deny(w)
			return
		}
		m.touch(p)
		proxy.ServeHTTP(w, r)
	})
}

func deny(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	w.Write([]byte(deniedPage))
}

// auth trades a ticket for the preview's cookie, then goes to the page's
// root: never anywhere the request names.
func (m *Manager) auth(w http.ResponseWriter, r *http.Request, p *preview) {
	if r.Method != http.MethodGet {
		deny(w)
		return
	}
	// a ticket is spent even by a browser that already has the cookie (a
	// reload of this address then still works)
	fresh := m.redeem(r.URL.Query().Get("t"), p.info.Port)
	if !fresh && !hasSecret(r, p.cookie, p.secret) {
		deny(w)
		return
	}
	m.touch(p)
	http.SetCookie(w, &http.Cookie{Name: p.cookie, Value: p.secret, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

// hasSecret checks every cookie of that name: a page may add one of the same
// name with a longer path, which the browser then sends first.
func hasSecret(r *http.Request, name, secret string) bool {
	ok := false
	for _, c := range r.Cookies() {
		if c.Name == name && subtle.ConstantTimeCompare([]byte(c.Value), []byte(secret)) == 1 {
			ok = true
		}
	}
	return ok
}

// originOK admits cross-origin requests only from an open preview on the
// same host (one preview's page may use another, e.g. a frontend and its
// API); the request's own origin is one of them.
func (m *Manager) originOK(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Path != "" && u.Path != "/" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return false
	}
	if !sameHost(u.Hostname(), m.Host) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.open[port]
	return ok
}

func sameHost(a, b string) bool {
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia != nil && ib != nil {
		return ia.Equal(ib)
	}
	return strings.EqualFold(a, b)
}

// reservedCookie is a name the upstream never sees nor sets: the hub's login
// cookie and every preview's.
func reservedCookie(name, hub string) bool {
	return name == hub || strings.HasPrefix(name, CookiePrefix)
}

// filterCookies drops the reserved cookies from the Cookie header and keeps
// the page's own exactly as sent.
func filterCookies(h http.Header, hub string) {
	var keep []string
	for _, line := range h.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			name, _, _ := strings.Cut(part, "=")
			if reservedCookie(strings.TrimSpace(name), hub) {
				continue
			}
			keep = append(keep, part)
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

// filterSetCookies stops the upstream from setting (or overwriting) the
// hub's cookie or a preview's: cookies are shared by every port of a host.
func filterSetCookies(h http.Header, hub string) {
	vals := h.Values("Set-Cookie")
	if len(vals) == 0 {
		return
	}
	h.Del("Set-Cookie")
	for _, v := range vals {
		name, _, _ := strings.Cut(v, "=")
		if !reservedCookie(strings.TrimSpace(name), hub) {
			h.Add("Set-Cookie", v)
		}
	}
}

// rewriteLocation points a redirect to the upstream's own address back at the
// preview.
func rewriteLocation(loc string, target int, origin string) string {
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" || u.Port() != strconv.Itoa(target) {
		return loc
	}
	switch h := u.Hostname(); {
	case h == "localhost", net.ParseIP(h) != nil && (net.ParseIP(h).IsLoopback() || net.ParseIP(h).IsUnspecified()):
		o, _ := url.Parse(origin)
		u.Scheme, u.Host = o.Scheme, o.Host
		return u.String()
	}
	return loc
}

// ---- connection tracking ----

// trackListener remembers its open connections so closing a preview can
// end them all, websockets included.
type trackListener struct {
	net.Listener
	mu     sync.Mutex
	conns  map[*trackConn]struct{}
	closed bool
}

type trackConn struct {
	net.Conn
	l    *trackListener
	once sync.Once
}

func (c *trackConn) Close() error {
	c.once.Do(func() {
		c.l.mu.Lock()
		delete(c.l.conns, c)
		c.l.mu.Unlock()
	})
	return c.Conn.Close()
}

func (l *trackListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc := &trackConn{Conn: c, l: l}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		c.Close()
		return nil, net.ErrClosed
	}
	l.conns[tc] = struct{}{}
	return tc, nil
}

func (l *trackListener) closeAll() {
	l.Listener.Close()
	l.mu.Lock()
	l.closed = true
	conns := make([]*trackConn, 0, len(l.conns))
	for c := range l.conns {
		conns = append(conns, c)
	}
	l.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}
