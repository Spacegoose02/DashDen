package dynacat

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveGzipTest(t *testing.T, acceptGzip bool, h http.HandlerFunc) *http.Response {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	if acceptGzip {
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	}
	rec := httptest.NewRecorder()
	gzipDynamicFunc(h).ServeHTTP(rec, req)
	return rec.Result()
}

func readMaybeGzip(t *testing.T, res *http.Response) string {
	t.Helper()
	var r io.Reader = res.Body
	if res.Header.Get("Content-Encoding") == "gzip" {
		gr, err := gzip.NewReader(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		r = gr
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGzipDynamicCompressesLargeHTML(t *testing.T) {
	body := "<!DOCTYPE html><html><body>" + strings.Repeat("<p>hello den</p>", 500) + "</body></html>"
	res := serveGzipTest(t, true, func(w http.ResponseWriter, r *http.Request) {
		// Several writes, no Content-Type set: the type is sniffed like net/http does.
		io.WriteString(w, body[:100])
		io.WriteString(w, body[100:])
	})

	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip, got %q", res.Header.Get("Content-Encoding"))
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("expected sniffed text/html, got %q", res.Header.Get("Content-Type"))
	}
	if got := readMaybeGzip(t, res); got != body {
		t.Fatalf("body changed after compression")
	}
}

func TestGzipDynamicLeavesOthersAlone(t *testing.T) {
	big := strings.Repeat("x", 4000)

	cases := map[string]struct {
		accept bool
		h      http.HandlerFunc
		status int
		body   string
	}{
		"client without gzip": {false, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, big)
		}, 200, big},
		"small answer": {true, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ok":true}`)
		}, 200, `{"ok":true}`},
		"image": {true, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			io.WriteString(w, big)
		}, 200, big},
		"not found": {true, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, big)
		}, 404, big},
		"redirect without body": {true, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/login")
			w.WriteHeader(http.StatusSeeOther)
		}, 303, ""},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			res := serveGzipTest(t, c.accept, c.h)
			if res.StatusCode != c.status {
				t.Fatalf("status %d, want %d", res.StatusCode, c.status)
			}
			if res.Header.Get("Content-Encoding") != "" {
				t.Fatalf("unexpected Content-Encoding %q", res.Header.Get("Content-Encoding"))
			}
			if got := readMaybeGzip(t, res); got != c.body {
				t.Fatalf("body changed")
			}
		})
	}
}

func TestGzipDynamicJSON(t *testing.T) {
	body := `{"items":[` + strings.Repeat(`{"title":"story"},`, 200) + `{}]}`
	res := serveGzipTest(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "123")
		io.WriteString(w, body)
	})
	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("expected gzip")
	}
	if res.Header.Get("Content-Length") != "" {
		t.Fatal("stale Content-Length kept")
	}
	if readMaybeGzip(t, res) != body {
		t.Fatal("body changed")
	}
}

func TestPrecompressedStaticAssets(t *testing.T) {
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fallback", "1")
	})
	h := precompressedStaticAssets("/static/abc", fallback)

	want, err := readAllFromStaticFS("js/page.js")
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ { // the second request is served from the stored bytes
		req := httptest.NewRequest("GET", "/static/abc/js/page.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		if res.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(res.Header.Get("Content-Type"), "javascript") {
			t.Fatalf("headers: %v", res.Header)
		}
		if !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
			t.Fatalf("cache: %q", res.Header.Get("Cache-Control"))
		}
		if readMaybeGzip(t, res) != string(want) {
			t.Fatal("body differs from the file")
		}
	}

	for name, req := range map[string]*http.Request{
		"no gzip": httptest.NewRequest("GET", "/static/abc/js/page.js", nil),
		"missing": func() *http.Request {
			r := httptest.NewRequest("GET", "/static/abc/js/nope.js", nil)
			r.Header.Set("Accept-Encoding", "gzip")
			return r
		}(),
		"png": func() *http.Request {
			r := httptest.NewRequest("GET", "/static/abc/logo.png", nil)
			r.Header.Set("Accept-Encoding", "gzip")
			return r
		}(),
		"range": func() *http.Request {
			r := httptest.NewRequest("GET", "/static/abc/js/page.js", nil)
			r.Header.Set("Accept-Encoding", "gzip")
			r.Header.Set("Range", "bytes=0-10")
			return r
		}(),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("X-Fallback") != "1" {
			t.Errorf("%s: expected the fallback handler", name)
		}
	}
}
