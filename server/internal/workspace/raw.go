package workspace

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
)

// Raw serving: the bytes of one file of the session's folder, for image and
// PDF previews and for downloads. The folder holds whatever Claude or a
// cloned repository put there, so nothing from it may run as a page on the
// hub's origin: only a few passive formats, recognised by their content and
// never by their name, are shown inline; everything else is a download.

// inlineType returns the media type a file may be shown inline as, decided
// from its first bytes, or "" when it must be downloaded.
func inlineType(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return "image/webp"
	case bytes.HasPrefix(head, []byte("%PDF-")):
		return "application/pdf"
	}
	return ""
}

// ErrNotFile is returned for a directory or a special file.
var ErrNotFile = errors.New("不是普通文件")

// ServeRaw writes the file rel (inside root) to w. download forces an
// attachment even for the inline types. Errors are returned before anything
// is written, so the caller can answer them.
func ServeRaw(w http.ResponseWriter, r *http.Request, root, rel string, download bool) error {
	real, clean, err := Resolve(root, rel)
	if err != nil {
		return err
	}
	f, err := os.Open(real)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return ErrNotFile
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	typ := inlineType(head[:n])
	name := path.Base(clean)
	if clean == "" {
		name = "file"
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	// no other origin may embed it, not even another port of this host
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "private, no-cache")
	switch {
	case typ == "application/pdf" && !download:
		// a PDF viewer does not run in a sandbox (browsers refuse to show it
		// there), so it is limited to frames of the hub's own pages instead
		h.Set("Content-Type", typ)
		h.Set("Content-Disposition", disposition("inline", name))
		h.Set("Content-Security-Policy", "frame-ancestors 'self'")
		h.Set("X-Frame-Options", "SAMEORIGIN")
	case typ != "" && !download:
		h.Set("Content-Type", typ)
		h.Set("Content-Disposition", disposition("inline", name))
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox; frame-ancestors 'self'")
		h.Set("X-Frame-Options", "SAMEORIGIN")
	default:
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", disposition("attachment", name))
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
	}
	// streams from the file, with ranges (PDF viewers ask for them)
	http.ServeContent(w, r, "", fi.ModTime(), f)
	return nil
}

// disposition builds a Content-Disposition value; mime quotes the name, and
// encodes non-ASCII ones as RFC 2231 (filename* with utf-8 percent-encoding).
func disposition(kind, name string) string {
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind
}
