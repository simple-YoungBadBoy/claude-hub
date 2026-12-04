package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// Over Tailscale (often through a DERP relay) bytes are the slow part: the
// web bundle and the bigger JSON answers go out gzipped.

// acceptsGzip reports whether the client takes a gzip body.
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, q, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") && strings.TrimSpace(q) != "q=0" {
			return true
		}
	}
	return false
}

// minGzip is the smallest body worth compressing.
const minGzip = 1400

var gzPool = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

// writeBody writes b, gzipped when that is worth it and the client takes it.
func writeBody(w http.ResponseWriter, r *http.Request, status int, b []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if len(b) < minGzip || !acceptsGzip(r) {
		w.WriteHeader(status)
		w.Write(b)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(status)
	gz := gzPool.Get().(*gzip.Writer)
	gz.Reset(w)
	gz.Write(b)
	gz.Close()
	gzPool.Put(gz)
}

// staticFile is one embedded web file, kept ready to serve.
type staticFile struct {
	typ  string
	etag string
	raw  []byte
	gz   []byte // nil when compressing doesn't pay
}

// staticFiles serves the embedded web build: content-hashed bundles cached
// forever, everything else revalidated by ETag; text gzipped once, up front.
type staticFiles struct {
	fsys  fs.FS
	mu    sync.Mutex
	files map[string]*staticFile
}

func newStaticFiles(fsys fs.FS) *staticFiles {
	return &staticFiles{fsys: fsys, files: map[string]*staticFile{}}
}

func (s *staticFiles) get(name string) *staticFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.files[name]; ok {
		return f
	}
	raw, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	f := &staticFile{raw: raw, etag: `"` + hex.EncodeToString(sum[:8]) + `"`, typ: mime.TypeByExtension(path.Ext(name))}
	if f.typ == "" {
		f.typ = http.DetectContentType(raw)
	}
	if len(raw) >= minGzip && compressible(f.typ) {
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		gz.Write(raw)
		gz.Close()
		if buf.Len() < len(raw)*9/10 {
			f.gz = buf.Bytes()
		}
	}
	s.files[name] = f
	return f
}

func compressible(typ string) bool {
	return strings.HasPrefix(typ, "text/") || strings.Contains(typ, "javascript") || strings.Contains(typ, "json") || strings.Contains(typ, "svg") || strings.Contains(typ, "xml")
}

func (s *staticFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	f := s.get(name)
	if f == nil || strings.HasSuffix(name, "/") {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	// only vite's content-hashed bundles are immutable; icons and the
	// manifest keep their names across releases
	if strings.HasPrefix(name, "assets/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	h.Set("Content-Type", f.typ)
	h.Set("ETag", f.etag)
	h.Set("Vary", "Accept-Encoding")
	if inm := r.Header.Get("If-None-Match"); inm != "" && strings.Contains(inm, f.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := f.raw
	if f.gz != nil && acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		body = f.gz
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	w.Write(body)
}
