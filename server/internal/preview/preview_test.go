package preview

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const hubCookie = "claudehub"
const hubToken = "the-hub-login-token"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// newManager makes a loopback manager with a fake clock; hubPort counts as
// the hub's own.
func newManager(t *testing.T, hubPort int) (*Manager, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	m := New("127.0.0.1", hubCookie, func(p int) bool { return p == hubPort })
	m.Now = c.now
	t.Cleanup(m.CloseAll)
	return m, c
}

// echoUpstream answers with the request it got, as JSON, and sets some
// cookies, including ones it must not be allowed to set.
func echoUpstream(t *testing.T) (*httptest.Server, int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "http://"+r.Host+"/landed", http.StatusFound)
			return
		case "/away":
			http.Redirect(w, r, "http://evil.example/x", http.StatusFound)
			return
		}
		w.Header().Add("Set-Cookie", "app=from-upstream; Path=/")
		w.Header().Add("Set-Cookie", hubCookie+"=overwritten; Path=/; HttpOnly")
		w.Header().Add("Set-Cookie", CookiePrefix+"1234=overwritten; Path=/")
		w.Header().Set("Clear-Site-Data", `"cookies"`)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"host": r.Host, "path": r.URL.Path, "header": r.Header})
	}))
	t.Cleanup(srv.Close)
	return srv, portOf(t, srv.URL)
}

func portOf(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}

var noRedirect = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       5 * time.Second,
}

func get(t *testing.T, raw string, mod func(r *http.Request)) *http.Response {
	t.Helper()
	r, _ := http.NewRequest("GET", raw, nil)
	if mod != nil {
		mod(r)
	}
	res, err := noRedirect.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

// login redeems a fresh ticket and returns the preview's cookie.
func login(t *testing.T, m *Manager, p Info) *http.Cookie {
	t.Helper()
	u, err := m.Ticket(p.Port)
	if err != nil {
		t.Fatal(err)
	}
	res := get(t, u, nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("ticket: %d", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == CookiePrefix+strconv.Itoa(p.Port) {
			return c
		}
	}
	t.Fatalf("no preview cookie in %v", res.Header["Set-Cookie"])
	return nil
}

func withCookie(c *http.Cookie) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value}) }
}

func TestTicket(t *testing.T) {
	m, clk := newManager(t, 0)
	_, up1 := echoUpstream(t)
	_, up2 := echoUpstream(t)
	a, err := m.Open("s", up1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Open("s", up2)
	if err != nil {
		t.Fatal(err)
	}
	if a.Port == up1 || !strings.HasPrefix(a.Origin, "http://127.0.0.1:") {
		t.Fatalf("loopback previews take a free port: %+v", a)
	}

	u, _ := m.Ticket(a.Port)
	if !strings.HasPrefix(u, a.Origin+AuthPath+"?t=") {
		t.Fatalf("ticket url %q", u)
	}
	res := get(t, u+"&next=http://evil.example/", nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("redeem: %d %q (never a caller's target)", res.StatusCode, res.Header.Get("Location"))
	}
	var ck *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == CookiePrefix+strconv.Itoa(a.Port) {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" || len(ck.Value) < 32 || ck.Value == hubToken {
		t.Fatalf("cookie %+v", ck)
	}
	if res := get(t, a.Origin+"/", withCookie(ck)); res.StatusCode != 200 {
		t.Fatalf("with cookie: %d", res.StatusCode)
	}

	// single use
	if res := get(t, u, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("second use: %d", res.StatusCode)
	}
	// expiry
	u2, _ := m.Ticket(a.Port)
	clk.add(TicketTTL + time.Second)
	if res := get(t, u2, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired: %d", res.StatusCode)
	}
	// good for its own preview only, and spent by the wrong one
	u3, _ := m.Ticket(a.Port)
	tk := u3[strings.Index(u3, "?t=")+3:]
	if res := get(t, b.Origin+AuthPath+"?t="+tk, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong preview: %d", res.StatusCode)
	}
	if res := get(t, u3, nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a ticket tried on the wrong preview is spent: %d", res.StatusCode)
	}
	// no ticket, made-up ticket
	for _, q := range []string{"", "?t=", "?t=00112233"} {
		if res := get(t, a.Origin+AuthPath+q, nil); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth%s: %d", q, res.StatusCode)
		}
	}
	// a cookie of preview a does nothing for b
	if res := get(t, b.Origin+"/", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: CookiePrefix + strconv.Itoa(b.Port), Value: ck.Value})
	}); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a's secret on b: %d", res.StatusCode)
	}
	if _, err := m.Ticket(12345); err == nil {
		t.Error("ticket for a preview that isn't open")
	}
}

func TestNoCookieRefused(t *testing.T) {
	m, _ := newManager(t, 0)
	_, up := echoUpstream(t)
	p, err := m.Open("s", up)
	if err != nil {
		t.Fatal(err)
	}
	name := CookiePrefix + strconv.Itoa(p.Port)
	for _, c := range []struct {
		name string
		mod  func(*http.Request)
	}{
		{"nothing", nil},
		{"hub token as cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: hubCookie, Value: hubToken}) }},
		{"hub token as bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+hubToken) }},
		{"hub token under the preview's name", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: hubToken}) }},
		{"empty secret", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: ""}) }},
	} {
		res := get(t, p.Origin+"/some/page", c.mod)
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "Claude Hub") {
			t.Errorf("%s: %d %q", c.name, res.StatusCode, body)
		}
	}
	// a page's own cookie of the same name (longer path) does not shadow the real one
	ck := login(t, m, p)
	res := get(t, p.Origin+"/", func(r *http.Request) {
		r.Header.Set("Cookie", name+"=junk; "+name+"="+ck.Value)
	})
	if res.StatusCode != 200 {
		t.Errorf("shadowed cookie: %d", res.StatusCode)
	}
}

func TestProxyHeaders(t *testing.T) {
	m, _ := newManager(t, 0)
	_, up := echoUpstream(t)
	p, _ := m.Open("s", up)
	ck := login(t, m, p)
	res := get(t, p.Origin+"/path?q=1", func(r *http.Request) {
		r.Header.Set("Cookie", strings.Join([]string{
			"app=1", hubCookie + "=" + hubToken, ck.Name + "=" + ck.Value, CookiePrefix + "9999=other", "theme=dark",
		}, "; "))
		r.Header.Set("Origin", p.Origin)
	})
	var got struct {
		Host   string
		Path   string
		Header http.Header
	}
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if c := got.Header.Get("Cookie"); c != "app=1; theme=dark" {
		t.Errorf("upstream got cookies %q", c)
	}
	if strings.Contains(fmt.Sprint(got.Header), hubToken) || strings.Contains(fmt.Sprint(got.Header), ck.Value) {
		t.Errorf("a secret reached the upstream: %v", got.Header)
	}
	if got.Host != "127.0.0.1:"+strconv.Itoa(up) || got.Path != "/path" {
		t.Errorf("host %q path %q", got.Host, got.Path)
	}
	if got.Header.Get("X-Forwarded-Host") != strings.TrimPrefix(p.Origin, "http://") || got.Header.Get("X-Forwarded-Proto") != "http" || got.Header.Get("X-Forwarded-For") != "127.0.0.1" {
		t.Errorf("forwarded headers: %v", got.Header)
	}
	if o := got.Header.Get("Origin"); o != "http://127.0.0.1:"+strconv.Itoa(up) {
		t.Errorf("the page's own origin is the upstream's: %q", o)
	}
	// the upstream can't set the hub's or a preview's cookie, nor clear them
	sc := strings.Join(res.Header.Values("Set-Cookie"), "\n")
	if !strings.Contains(sc, "app=from-upstream") || strings.Contains(sc, hubCookie+"=") || strings.Contains(sc, CookiePrefix) {
		t.Errorf("Set-Cookie passed on: %q", sc)
	}
	if res.Header.Get("Clear-Site-Data") != "" {
		t.Error("Clear-Site-Data passed on")
	}
	// a redirect to the upstream's own address comes back to the preview; others are the page's business
	if loc := get(t, p.Origin+"/redirect", withCookie(ck)).Header.Get("Location"); loc != p.Origin+"/landed" {
		t.Errorf("redirect: %q", loc)
	}
	if loc := get(t, p.Origin+"/away", withCookie(ck)).Header.Get("Location"); loc != "http://evil.example/x" {
		t.Errorf("redirect away: %q", loc)
	}
}

func TestOriginRule(t *testing.T) {
	m, _ := newManager(t, 7788)
	_, up1 := echoUpstream(t)
	_, up2 := echoUpstream(t)
	a, _ := m.Open("s", up1)
	b, _ := m.Open("s", up2)
	ck := login(t, m, a)
	host := "127.0.0.1"
	for _, c := range []struct {
		origin string
		code   int
	}{
		{"", 200},
		{a.Origin, 200},
		{b.Origin, 200}, // another open preview (a frontend calling its API)
		{"http://" + host + ":7788", 403},
		{fmt.Sprintf("http://%s:%d", host, up1), 403}, // the upstream itself is no preview
		{fmt.Sprintf("http://evil.example:%d", a.Port), 403},
		{fmt.Sprintf("https://%s:%d", host, a.Port), 403},
		{"null", 403},
		{"garbage", 403},
	} {
		res := get(t, a.Origin+"/", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
			if c.origin != "" {
				r.Header.Set("Origin", c.origin)
			}
		})
		if res.StatusCode != c.code {
			t.Errorf("Origin %q: %d, want %d", c.origin, res.StatusCode, c.code)
		}
	}
	// the ticket endpoint too
	u, _ := m.Ticket(a.Port)
	if res := get(t, u, func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }); res.StatusCode != 403 {
		t.Errorf("auth from another site: %d", res.StatusCode)
	}
}

func TestPortValidation(t *testing.T) {
	_, up := echoUpstream(t)
	m, _ := newManager(t, up) // the upstream's port is the hub's here
	for _, port := range []int{0, 22, 80, 443, 1023, 65536, -1, up} {
		if _, err := m.Open("s", port); err == nil {
			t.Errorf("port %d accepted", port)
		}
	}
	// nothing listening
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	free := l.Addr().(*net.TCPAddr).Port
	l.Close()
	if _, err := m.Open("s", free); err == nil || !strings.Contains(err.Error(), "没有程序在监听") {
		t.Errorf("free port: %v", err)
	}
	// another preview's own port
	_, up2 := echoUpstream(t)
	p, err := m.Open("s", up2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Open("s", p.Port); err == nil {
		t.Error("a preview of a preview")
	}
	// the same upstream twice is the same preview
	if q, err := m.Open("other", up2); err != nil || q.Port != p.Port || len(m.List()) != 1 {
		t.Errorf("reopen: %+v %v", q, err)
	}
}

func TestCap(t *testing.T) {
	m, _ := newManager(t, 0)
	for i := 0; i < MaxOpen; i++ {
		_, up := echoUpstream(t)
		if _, err := m.Open("s", up); err != nil {
			t.Fatal(i, err)
		}
	}
	_, up := echoUpstream(t)
	if _, err := m.Open("s", up); err == nil || !strings.Contains(err.Error(), "最多") {
		t.Fatalf("ninth: %v", err)
	}
	m.Close(m.List()[0].Port)
	if _, err := m.Open("s", up); err != nil {
		t.Fatalf("after closing one: %v", err)
	}
}

func refused(t *testing.T, origin string) bool {
	t.Helper()
	c, err := net.DialTimeout("tcp", strings.TrimPrefix(origin, "http://"), time.Second)
	if err == nil {
		c.Close()
		return false
	}
	return true
}

func TestIdleExpiry(t *testing.T) {
	m, clk := newManager(t, 0)
	_, up := echoUpstream(t)
	p, _ := m.Open("s", up)
	ck := login(t, m, p)
	var changes [][]Info
	m.OnChange = func(l []Info) { changes = append(changes, l) }
	clk.add(IdleTimeout - time.Minute)
	get(t, p.Origin+"/", withCookie(ck)) // a request resets the clock
	clk.add(IdleTimeout - time.Minute)
	m.Sweep()
	if len(m.List()) != 1 {
		t.Fatal("closed although used")
	}
	// refused requests don't keep it alive
	get(t, p.Origin+"/", nil)
	clk.add(time.Minute)
	m.Sweep()
	if len(m.List()) != 0 || len(changes) != 1 {
		t.Fatalf("idle preview still open: %v %v", m.List(), changes)
	}
	if !refused(t, p.Origin) {
		t.Error("port still accepts connections")
	}
}

func TestClosedWithSession(t *testing.T) {
	m, _ := newManager(t, 0)
	_, up1 := echoUpstream(t)
	_, up2 := echoUpstream(t)
	a, _ := m.Open("one", up1)
	b, _ := m.Open("two", up2)
	m.Renamed("two", "deux")
	m.Sessions([]string{"one", "deux", "other"})
	if len(m.List()) != 2 {
		t.Fatalf("renamed session's preview closed: %v", m.List())
	}
	m.Sessions([]string{"deux"})
	if l := m.List(); len(l) != 1 || l[0].Port != b.Port || l[0].Session != "deux" {
		t.Fatalf("list %v", l)
	}
	if !refused(t, a.Origin) {
		t.Error("closed session's preview still listens")
	}
	m.CloseAll()
	if !refused(t, b.Origin) || len(m.List()) != 0 {
		t.Error("CloseAll left one open")
	}
}

func TestWebsocketAndStream(t *testing.T) {
	m, _ := newManager(t, 0)
	release := make(chan struct{})
	var up websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				typ, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				c.WriteMessage(typ, append([]byte("echo: "), msg...))
			}
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			<-release // the second event waits until the first has arrived
			fmt.Fprint(w, "data: two\n\n")
		}
	}))
	defer srv.Close()
	p, err := m.Open("s", portOf(t, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	ck := login(t, m, p)
	hdr := http.Header{}
	hdr.Set("Cookie", ck.Name+"="+ck.Value)
	hdr.Set("Origin", p.Origin)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(p.Origin, "http")+"/ws", hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.WriteMessage(websocket.TextMessage, []byte("hi"))
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, msg, err := ws.ReadMessage(); err != nil || string(msg) != "echo: hi" {
		t.Fatalf("echo: %q %v", msg, err)
	}
	// without the cookie no websocket
	if _, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(p.Origin, "http")+"/ws", nil); err == nil || res == nil || res.StatusCode != 401 {
		t.Errorf("websocket without cookie: %v", err)
	}

	res := get(t, p.Origin+"/events", withCookie(ck))
	br := bufio.NewReader(res.Body)
	line, err := br.ReadString('\n')
	if err != nil || line != "data: one\n" {
		t.Fatalf("first event: %q %v", line, err)
	}
	close(release)
	br.ReadString('\n')
	if line, _ := br.ReadString('\n'); line != "data: two\n" {
		t.Fatalf("second event: %q", line)
	}

	// closing the preview ends the open websocket too
	m.Close(p.Port)
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Error("websocket survived the close")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Error("websocket still open after the close")
	}
}

func TestProcIP(t *testing.T) {
	for in, want := range map[string]string{
		"0100007F":                         "127.0.0.1",
		"00000000":                         "0.0.0.0",
		"0000000000000000FFFF00000100007F": "127.0.0.1",
		"00000000000000000000000001000000": "::1",
		"00000000000000000000000000000000": "::",
	} {
		if got := procIP(in); got == nil || got.String() != want {
			t.Errorf("%s: %v, want %s", in, got, want)
		}
	}
	if procIP("zz") != nil || procIP("0100") != nil {
		t.Error("bad input decoded")
	}
}

func TestListeningFakeProc(t *testing.T) {
	root := t.TempDir()
	old := Proc
	Proc = root
	defer func() { Proc = old }()
	w := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	head := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	w("net/tcp", head+
		"   0: 0100007F:1435 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 111 1\n"+ // 127.0.0.1:5173
		"   1: 0152A8C0:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 222 1\n"+ // 192.168.82.1:8080: not via loopback
		"   2: 0100007F:2328 0100007F:9C40 01 00000000:00000000 00:00000000 00000000  1000        0 333 1\n") // established
	w("net/tcp6", head+
		"   0: 00000000000000000000000000000000:0BB8 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 444 1\n") // [::]:3000
	// pane 10 → child 11 (node, two sockets) ; 20 is someone else's
	w("10/stat", "10 (bash) S 1 0")
	w("11/stat", "11 (node (dev)) S 10 0")
	w("11/comm", "node\n")
	w("20/stat", "20 (other) S 1 0")
	w("20/comm", "other\n")
	os.MkdirAll(filepath.Join(root, "10/fd"), 0o755)
	os.MkdirAll(filepath.Join(root, "11/fd"), 0o755)
	os.MkdirAll(filepath.Join(root, "20/fd"), 0o755)
	for fd, target := range map[string]string{"11/fd/3": "socket:[111]", "11/fd/4": "socket:[222]", "11/fd/5": "socket:[333]", "11/fd/6": "socket:[444]", "11/fd/7": "/dev/null", "20/fd/3": "socket:[444]"} {
		if err := os.Symlink(target, filepath.Join(root, fd)); err != nil {
			t.Fatal(err)
		}
	}
	got := Listening([]int{10})
	if fmt.Sprint(got) != "[{3000 node} {5173 node}]" {
		t.Errorf("got %v", got)
	}
	if l := Listening([]int{99}); len(l) != 0 {
		t.Errorf("unknown pid: %v", l)
	}
}

func TestListeningReal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	for _, p := range Listening([]int{os.Getpid()}) {
		if p.Port == port {
			return
		}
	}
	t.Errorf("own listener %d not found", port)
}
