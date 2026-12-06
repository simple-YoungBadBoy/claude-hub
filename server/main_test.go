package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"claudehub/internal/workspace"
)

func TestCheckOrigin(t *testing.T) {
	cases := []struct {
		name, remote, host, origin, fwd string
		ok                              bool
	}{
		{"same host", "100.64.0.2:5000", "100.82.0.1:7788", "http://100.82.0.1:7788", "", true},
		{"mac app forwarder", "100.64.0.2:5000", "127.0.0.1:17788", "http://127.0.0.1:17788", "", true},
		{"no origin (curl)", "100.64.0.2:5000", "100.82.0.1:7788", "", "", true},
		{"other site", "100.64.0.2:5000", "100.82.0.1:7788", "https://evil.example", "", false},
		{"tailscale serve", "127.0.0.1:5000", "127.0.0.1:7788", "https://hub.tail.ts.net", "hub.tail.ts.net", true},
		{"forwarded header from a remote peer is ignored", "100.64.0.2:5000", "100.82.0.1:7788", "https://evil.example", "evil.example", false},
		{"serve but origin differs", "127.0.0.1:5000", "127.0.0.1:7788", "https://evil.example", "hub.tail.ts.net", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/ws/events", nil)
		r.RemoteAddr, r.Host = c.remote, c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.fwd != "" {
			r.Header.Set("X-Forwarded-Host", c.fwd)
		}
		if got := checkOrigin(r); got != c.ok {
			t.Errorf("%s: got %v, want %v", c.name, got, c.ok)
		}
	}
}

func TestUploadExt(t *testing.T) {
	for in, want := range map[string]string{
		"a.PNG":               ".png",
		"photo.jpeg":          ".jpeg",
		"noext":               "",
		"a.p ng x":            "", // a space would split the pasted path in two
		"a.$(rm)":             "",
		"a.verylongextension": "",
		"report.tar.gz":       ".gz",
	} {
		if got := uploadExt(in); got != want {
			t.Errorf("uploadExt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPruneUploads(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	gone := filepath.Join(root, "gone")
	for _, d := range []string{live, gone} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	write := func(p string, mod time.Time) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, mod, mod)
	}
	write(filepath.Join(live, "old.png"), old)
	write(filepath.Join(live, "new.png"), time.Now())
	write(filepath.Join(gone, "old.png"), old)

	pruneUploads(root, 14*24*time.Hour)

	if _, err := os.Stat(filepath.Join(live, "old.png")); !os.IsNotExist(err) {
		t.Error("old upload kept")
	}
	if _, err := os.Stat(filepath.Join(live, "new.png")); err != nil {
		t.Error("recent upload deleted:", err)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Error("emptied folder kept")
	}
}

func TestStreamAuth(t *testing.T) {
	s := &server{token: "secret-token"}
	called := false
	h := s.stream(func(w http.ResponseWriter, r *http.Request) error {
		called = true
		w.Write([]byte("bytes"))
		return nil
	})
	for _, c := range []struct {
		name, cookie, bearer string
		ok                   bool
	}{
		{"no token", "", "", false},
		{"wrong cookie", "nope", "", false},
		{"cookie", "secret-token", "", true},
		{"bearer", "", "secret-token", true},
	} {
		called = false
		r := httptest.NewRequest("GET", "/api/sessions/x/raw?path=a.png", nil)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
		}
		if c.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		w := httptest.NewRecorder()
		h(w, r)
		if called != c.ok {
			t.Errorf("%s: handler called = %v", c.name, called)
		}
		if !c.ok && w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", c.name, w.Code)
		}
	}
	// errors are answered as JSON, a path outside the folder as 403
	h = s.stream(func(w http.ResponseWriter, r *http.Request) error { return workspace.ErrOutside })
	r := httptest.NewRequest("GET", "/api/sessions/x/raw?path=../x", nil)
	r.Header.Set("Authorization", "Bearer secret-token")
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusForbidden || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("outside: %d %v", w.Code, w.Header())
	}
}
