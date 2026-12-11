package webui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

//go:embed all:dist
var embedded embed.FS

type file struct {
	data  []byte
	ctype string
	etag  string
}

type handler struct {
	files map[string]*file // key: path without leading slash
}

var (
	defaultOnce sync.Once
	defaultH    http.Handler
)

// Handler returns the handler for the embedded bundle.
func Handler() http.Handler {
	defaultOnce.Do(func() {
		sub, err := fs.Sub(embedded, "dist")
		if err != nil {
			panic(err)
		}
		defaultH = New(sub)
	})
	return defaultH
}

// HasBundle reports whether the embedded bundle is a real build (it has an
// assets folder) rather than the placeholder.
func HasBundle() bool {
	_, err := fs.Stat(embedded, "dist/assets")
	return err == nil
}

// New serves fsys with the rules in the package comment. The files are read
// into memory once.
func New(fsys fs.FS) http.Handler {
	h := &handler{files: map[string]*file{}}
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if hidden(p) {
			if d.IsDir() && p != "." {
				return fs.SkipDir
			}
			if !d.IsDir() {
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		h.files[p] = &file{data: data, ctype: contentType(p, data), etag: `"` + hex.EncodeToString(sum[:12]) + `"`}
		return nil
	})
	return h
}

func hidden(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." {
			return true
		}
	}
	return false
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if p == "" {
		p = "index.html"
	}
	f, ok := h.files[p]
	if !ok || hidden(p) {
		if strings.HasPrefix(p, "assets/") || path.Ext(p) != "" && p != "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
			http.Error(w, "Not found.", http.StatusNotFound)
			return
		}
		p = "index.html"
		if f, ok = h.files[p]; !ok {
			http.Error(w, "The admin UI is not built into this binary.", http.StatusNotFound)
			return
		}
	}
	hd := w.Header()
	hd.Set("Content-Type", f.ctype)
	hd.Set("ETag", f.etag)
	if strings.HasPrefix(p, "assets/") {
		hd.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		hd.Set("Cache-Control", "no-cache")
	}
	// ServeContent handles If-None-Match / Range / HEAD.
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.data))
}

var types = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".json":        "application/json",
	".map":         "application/json",
	".webmanifest": "application/manifest+json",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".avif":        "image/avif",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".otf":         "font/otf",
	".txt":         "text/plain; charset=utf-8",
	".wasm":        "application/wasm",
}

func contentType(p string, data []byte) string {
	if t, ok := types[strings.ToLower(path.Ext(p))]; ok {
		return t
	}
	t := http.DetectContentType(data)
	if strings.HasPrefix(t, "text/html") {
		// Never let an unknown file be rendered as HTML.
		return "text/plain; charset=utf-8"
	}
	return t
}
