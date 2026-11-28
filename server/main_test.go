package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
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
