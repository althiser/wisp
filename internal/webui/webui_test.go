package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func serve(h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHandler(t *testing.T) {
	h := New(fstest.MapFS{
		"index.html":            {Data: []byte("<!doctype html><title>x</title>")},
		"favicon.svg":           {Data: []byte("<svg/>")},
		"assets/index-abc.js":   {Data: []byte("console.log(1)")},
		"assets/index-abc.css":  {Data: []byte("body{}")},
		"assets/font.woff2":     {Data: []byte("wOF2")},
		"assets/_chunk-x.js":    {Data: []byte("x")},
		".secret":               {Data: []byte("no")},
		"assets/.hidden/a.js":   {Data: []byte("no")},
		"robots.unknownext":     {Data: []byte("<html>hi</html>")},
		"nested/page/index.htm": {Data: []byte("x")},
	})
	cases := []struct {
		path, ctype, cache string
		status             int
		body               string
	}{
		{"/", "text/html; charset=utf-8", "no-cache", 200, "<!doctype"},
		{"/index.html", "text/html; charset=utf-8", "no-cache", 200, "<!doctype"},
		{"/sites/shop/deploys/01J", "text/html; charset=utf-8", "no-cache", 200, "<!doctype"},
		{"/settings", "text/html; charset=utf-8", "no-cache", 200, "<!doctype"},
		{"/assets/index-abc.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 200, "console"},
		{"/assets/index-abc.css", "text/css; charset=utf-8", "public, max-age=31536000, immutable", 200, "body"},
		{"/assets/font.woff2", "font/woff2", "public, max-age=31536000, immutable", 200, ""},
		{"/assets/_chunk-x.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", 200, "x"},
		{"/favicon.svg", "image/svg+xml", "no-cache", 200, "<svg"},
		{"/assets/missing.js", "", "no-cache", 404, ""},
		{"/assets/no-ext", "", "no-cache", 404, ""},
		{"/missing.png", "", "no-cache", 404, ""},
		{"/.secret", "", "no-cache", 404, ""},
		{"/assets/.hidden/a.js", "", "no-cache", 404, ""},
		{"/robots.unknownext", "text/plain; charset=utf-8", "no-cache", 200, ""},
		{"/../../etc/passwd", "text/html; charset=utf-8", "no-cache", 200, "<!doctype"}, // cleaned, then SPA fallback
		{"/assets/../.secret", "", "no-cache", 404, ""},
	}
	for _, c := range cases {
		w := serve(h, "GET", c.path, nil)
		if w.Code != c.status {
			t.Errorf("%s: status %d, want %d", c.path, w.Code, c.status)
			continue
		}
		if c.ctype != "" && w.Header().Get("Content-Type") != c.ctype {
			t.Errorf("%s: content type %q, want %q", c.path, w.Header().Get("Content-Type"), c.ctype)
		}
		if c.cache != "" && w.Header().Get("Cache-Control") != c.cache {
			t.Errorf("%s: cache %q, want %q", c.path, w.Header().Get("Cache-Control"), c.cache)
		}
		if !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: body %q", c.path, w.Body.String())
		}
	}

	// Revalidation.
	w := serve(h, "GET", "/", nil)
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if w := serve(h, "GET", "/", map[string]string{"If-None-Match": etag}); w.Code != 304 {
		t.Fatalf("If-None-Match: %d", w.Code)
	}
	if w := serve(h, "HEAD", "/assets/index-abc.js", nil); w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("HEAD: %d %d", w.Code, w.Body.Len())
	}
	if w := serve(h, "POST", "/", nil); w.Code != 405 {
		t.Fatalf("POST: %d", w.Code)
	}
}

func TestNoIndex(t *testing.T) {
	h := New(fstest.MapFS{"assets/a.js": {Data: []byte("x")}})
	if w := serve(h, "GET", "/somewhere", nil); w.Code != 404 {
		t.Fatalf("missing index: %d", w.Code)
	}
}

func TestEmbedded(t *testing.T) {
	w := serve(Handler(), "GET", "/", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "NextServer") {
		t.Fatalf("embedded index: %d %q", w.Code, w.Body.String())
	}
	if w := serve(Handler(), "GET", "/.gitignore", nil); w.Code != 404 {
		t.Fatalf(".gitignore served: %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "<script>") {
		t.Fatal("index.html has an inline script, which the CSP forbids")
	}
}
