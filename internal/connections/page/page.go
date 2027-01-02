// Package page serves the web page a phone reaches a Factor through
// (docs/connect.md), as `go run ./internal/connections/page/make` built it.
package page

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Named holds what marks a file named after what is in it, which therefore never
// changes: page-1f0c9d2e7ab4.js.
var Named = regexp.MustCompile(`-[0-9a-f]{12}\.\w+$`)

// types are the files a page is made of. A system may know them by other names, or
// none, and a browser runs nothing that is sent under a wrong one.
var types = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
	".wasm": "application/wasm", ".svg": "image/svg+xml", ".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8",
}

// Handler serves the page built into dir, with the headers that keep other sites out
// of it. What the page itself may load, its own policy says. It keeps nothing of dir
// open, so a newer page can take its place.
func Handler(dir string) (http.Handler, error) {
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
		return nil, errors.New(dir + " holds no page: build one with make page")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), geolocation=(), microphone=(), payment=(), usb=()")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		// A link may not choose what part of the page opens in front of the user.
		h.Set("Document-Policy", "force-load-at-top")
		// Any other way to write a path to the same file would end up in the links the
		// page hands out.
		name := cmp.Or(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "index.html")
		kind := types[path.Ext(name)]
		if kind == "" || strings.Contains(name, "/") || r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		f, err := open(dir, name, strings.Contains(r.Header.Get("Accept-Encoding"), "gzip"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		h.Set("Content-Type", kind)
		h.Set("Vary", "Accept-Encoding")
		// no-transform: what stands between may not put a script of its own in the page.
		h.Set("Cache-Control", "no-cache, no-transform")
		if Named.MatchString(name) {
			h.Set("Cache-Control", "public, max-age=31536000, immutable, no-transform")
		}
		if strings.HasSuffix(f.Name(), ".gz") {
			h.Set("Content-Encoding", "gzip")
		}
		// By its bytes and not its date, which a build that is the same every time sets to
		// the same for every version.
		if !Named.MatchString(name) {
			sum := sha256.New()
			if _, err := io.Copy(sum, f); err != nil {
				http.Error(w, "the page cannot be read", http.StatusInternalServerError)
				return
			}
			h.Set("ETag", fmt.Sprintf("%q", hex.EncodeToString(sum.Sum(nil)[:16])))
		}
		http.ServeContent(w, r, "", time.Time{}, f)
	}), nil
}

// open opens a file of the page, or the compressed copy beside it.
func open(dir, name string, zipped bool) (*os.File, error) {
	if zipped {
		if f, err := os.OpenInRoot(dir, name+".gz"); err == nil {
			return f, nil
		}
	}
	return os.OpenInRoot(dir, name)
}
