package main

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestAcceptsGzip(t *testing.T) {
	for in, want := range map[string]bool{
		"":                  false,
		"gzip":              true,
		"gzip, deflate, br": true,
		"br;q=1.0, GZIP":    true,
		"gzip;q=0":          false,
		"deflate":           false,
		"x-gzip-ish":        false,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", in)
		if got := acceptsGzip(r); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", in, got, want)
		}
	}
}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestStaticFiles(t *testing.T) {
	big := strings.Repeat("console.log('hello');\n", 500)
	h := newStaticFiles(fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><title>x</title>")},
		"assets/app-1a.js": {Data: []byte(big)},
		"icon-192.png":     {Data: []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 3000))},
	})
	get := func(path, enc, inm string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		if enc != "" {
			r.Header.Set("Accept-Encoding", enc)
		}
		if inm != "" {
			r.Header.Set("If-None-Match", inm)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := get("/assets/app-1a.js", "gzip", "")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("bundle: %d %q", w.Code, w.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Error("hashed bundle not immutable")
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Errorf("type %q", w.Header().Get("Content-Type"))
	}
	if w.Body.Len() >= len(big)/4 || gunzip(t, w.Body.Bytes()) != big {
		t.Errorf("gzip body %d bytes for %d", w.Body.Len(), len(big))
	}

	if w := get("/assets/app-1a.js", "", ""); w.Header().Get("Content-Encoding") != "" || w.Body.String() != big {
		t.Error("plain body for a client without gzip")
	}

	w = get("/", "gzip", "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" || !strings.Contains(w.Body.String(), "<title>") {
		t.Fatalf("index: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	etag := w.Header().Get("ETag")
	if w := get("/", "gzip", etag); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("revalidation: %d", w.Code)
	}

	if w := get("/icon-192.png", "gzip", ""); w.Header().Get("Content-Encoding") != "" {
		t.Error("png gzipped")
	}
	for _, p := range []string{"/nope.js", "/assets/", "/../main.go"} {
		if w := get(p, "gzip", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

func TestAPIGzip(t *testing.T) {
	s := &server{token: "t0k"}
	big := strings.Repeat("x", 5000)
	h := s.api(func(r *http.Request) (any, error) {
		if r.URL.Query().Get("fail") != "" {
			return nil, errors.New("bad " + big)
		}
		return map[string]string{"v": big}, nil
	})
	call := func(path, enc string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Encoding", enc)
		r.Header.Set("Authorization", "Bearer t0k")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := call("/x", "gzip")
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(gunzip(t, w.Body.Bytes()), big) {
		t.Fatalf("gzip api: %d %q", w.Code, w.Header().Get("Content-Encoding"))
	}
	if w := call("/x", ""); w.Header().Get("Content-Encoding") != "" || !strings.Contains(w.Body.String(), big) {
		t.Error("plain api body")
	}
	if w := call("/x?fail=1", "gzip"); w.Code != http.StatusBadRequest || !strings.Contains(gunzip(t, w.Body.Bytes()), `"error":"bad x`) {
		t.Errorf("error body: %d", w.Code)
	}
}
