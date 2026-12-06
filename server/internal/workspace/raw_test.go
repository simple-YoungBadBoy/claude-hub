package workspace

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

func rawGet(t *testing.T, root, rel string, download bool) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/raw", nil)
	return w, ServeRaw(w, r, root, rel, download)
}

func TestServeRaw(t *testing.T) {
	root := t.TempDir()
	files := map[string][]byte{
		"shot.png":     pngBytes,
		"photo.jpg":    []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00"),
		"anim.gif":     []byte("GIF89a\x01\x00\x01\x00"),
		"pic.webp":     []byte("RIFF\x24\x00\x00\x00WEBPVP8 "),
		"doc.pdf":      []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n"),
		"fake.png":     []byte("<html><script>alert(1)</script></html>"),
		"logo.svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"page.html":    []byte("<!doctype html><p>hi"),
		"notes.txt":    []byte("hello\n"),
		"报告 \"1\".pdf": []byte("%PDF-1.7\n"),
		"renamed.txt":  pngBytes, // a picture under another name is still a picture
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(root, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		path     string
		download bool
		typ      string
		inline   bool
	}{
		{"shot.png", false, "image/png", true},
		{"photo.jpg", false, "image/jpeg", true},
		{"anim.gif", false, "image/gif", true},
		{"pic.webp", false, "image/webp", true},
		{"doc.pdf", false, "application/pdf", true},
		{"renamed.txt", false, "image/png", true},
		{"shot.png", true, "application/octet-stream", false},
		{"doc.pdf", true, "application/octet-stream", false},
		{"fake.png", false, "application/octet-stream", false},
		{"logo.svg", false, "application/octet-stream", false},
		{"page.html", false, "application/octet-stream", false},
		{"notes.txt", false, "application/octet-stream", false},
	}
	for _, c := range cases {
		w, err := rawGet(t, root, c.path, c.download)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		h := w.Result().Header
		if got := h.Get("Content-Type"); got != c.typ {
			t.Errorf("%s (download=%v): type %q, want %q", c.path, c.download, got, c.typ)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", c.path)
		}
		if h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s: other origins may embed it", c.path)
		}
		cd := h.Get("Content-Disposition")
		csp := h.Get("Content-Security-Policy")
		if c.inline {
			if !strings.HasPrefix(cd, "inline") {
				t.Errorf("%s: disposition %q, want inline", c.path, cd)
			}
			if !strings.Contains(csp, "frame-ancestors 'self'") {
				t.Errorf("%s: csp %q may be framed elsewhere", c.path, csp)
			}
			if c.typ != "application/pdf" && !strings.Contains(csp, "sandbox") {
				t.Errorf("%s: image without sandbox: %q", c.path, csp)
			}
		} else {
			if !strings.HasPrefix(cd, "attachment") {
				t.Errorf("%s: disposition %q, want attachment", c.path, cd)
			}
			if !strings.Contains(csp, "sandbox") {
				t.Errorf("%s: attachment without sandbox: %q", c.path, csp)
			}
		}
		if w.Body.String() != string(files[c.path]) {
			t.Errorf("%s: body differs", c.path)
		}
	}

	// a non-ASCII name with quotes is encoded, not pasted into the header
	w, err := rawGet(t, root, "报告 \"1\".pdf", true)
	if err != nil {
		t.Fatal(err)
	}
	if cd := w.Result().Header.Get("Content-Disposition"); !strings.Contains(cd, "filename*=utf-8''%E6%8A%A5%E5%91%8A") {
		t.Errorf("non-ASCII name: %q", cd)
	}
}

func TestServeRawRefuses(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "work")
	os.Mkdir(root, 0o700)
	os.Mkdir(filepath.Join(root, "sub"), 0o700)
	secret := filepath.Join(parent, "secret.png")
	os.WriteFile(secret, pngBytes, 0o600)
	if err := os.Symlink(secret, filepath.Join(root, "link.png")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../secret.png", "sub/../../secret.png", secret, "link.png"} {
		w, err := rawGet(t, root, rel, false)
		if err != ErrOutside {
			t.Errorf("%s: err %v, want ErrOutside", rel, err)
		}
		if w.Body.Len() != 0 || len(w.Result().Header) != 0 {
			t.Errorf("%s: wrote a response", rel)
		}
	}
	if _, err := rawGet(t, root, "sub", false); err != ErrNotFile {
		t.Errorf("directory: %v", err)
	}
	if _, err := rawGet(t, root, "missing.png", false); err == nil {
		t.Error("missing file served")
	}
}

func TestReadMedia(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.bin"), pngBytes, 0o600)
	os.WriteFile(filepath.Join(root, "b.png"), []byte("<svg/>"), 0o600)
	if v, err := Read(root, "a.bin"); err != nil || v.Media != "image/png" || !v.Binary || v.Mod == 0 {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err := Read(root, "b.png"); err != nil || v.Media != "" {
		t.Fatalf("%+v %v", v, err)
	}
}
