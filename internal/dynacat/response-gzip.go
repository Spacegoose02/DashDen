package dynacat

import (
	"compress/gzip"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Pages, widget content and API answers are HTML or JSON built on every
// request, and a busy page (feeds, news coverage, monitors) easily runs to
// a few hundred kilobytes. Static assets were already gzipped; these weren't.
// Compressing them makes a page several times smaller on the wire, which is
// what a wall tablet on Wi-Fi or a phone away from home notices.
//
// The decision is made from the Content-Type once the handler has picked
// one, so redirects, empty answers, images and the event stream pass
// through untouched.

var compressibleContentTypes = []string{
	"text/html", "application/json", "text/plain", "text/css",
	"application/javascript", "text/javascript", "image/svg+xml",
}

// Answers this small gain nothing from compression.
const gzipMinBytes = 1024

func isCompressibleContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	for _, t := range compressibleContentTypes {
		if strings.HasPrefix(contentType, t) {
			return true
		}
	}
	return false
}

type dynamicGzipWriter struct {
	http.ResponseWriter
	status  int
	decided bool
	gz      *gzip.Writer
	buf     []byte
}

func (w *dynamicGzipWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
}

func (w *dynamicGzipWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.decided {
		if w.gz != nil {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}

	// Hold back the first bytes until there are enough to be worth compressing.
	w.buf = append(w.buf, p...)
	if len(w.buf) >= gzipMinBytes {
		if err := w.decide(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *dynamicGzipWriter) decide() error {
	w.decided = true
	h := w.Header()

	if h.Get("Content-Type") == "" && len(w.buf) > 0 {
		h.Set("Content-Type", http.DetectContentType(w.buf))
	}

	if w.status == http.StatusOK &&
		len(w.buf) >= gzipMinBytes &&
		h.Get("Content-Encoding") == "" &&
		isCompressibleContentType(h.Get("Content-Type")) {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		w.gz = gzipWriterPool.Get().(*gzip.Writer)
		w.gz.Reset(w.ResponseWriter)
	}

	w.ResponseWriter.WriteHeader(w.status)

	buf := w.buf
	w.buf = nil
	if len(buf) == 0 {
		return nil
	}
	if w.gz != nil {
		_, err := w.gz.Write(buf)
		return err
	}
	_, err := w.ResponseWriter.Write(buf)
	return err
}

func (w *dynamicGzipWriter) Flush() {
	if !w.decided {
		w.decide()
	}
	if w.gz != nil {
		w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *dynamicGzipWriter) finish() {
	if !w.decided {
		if w.status == 0 {
			// The handler wrote nothing at all; let net/http send its default.
			return
		}
		w.decide()
	}
	if w.gz != nil {
		w.gz.Close()
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}

func (w *dynamicGzipWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// gzipDynamicResponses compresses HTML and JSON answers for clients that accept gzip.
func gzipDynamicResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead ||
			r.Header.Get("Range") != "" ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Add("Vary", "Accept-Encoding")
		gw := &dynamicGzipWriter{ResponseWriter: w}
		defer gw.finish()

		next.ServeHTTP(gw, r)
	})
}

func gzipDynamicFunc(next http.HandlerFunc) http.Handler {
	return gzipDynamicResponses(next)
}

// Files under /static/<hash>/ change their address whenever their content
// changes, so browsers can keep them for a year instead of fetching them
// again every day.
const versionedAssetCacheDuration = 365 * 24 * time.Hour

var versionedAssetCacheControl = fmt.Sprintf("public, max-age=%d, immutable", int(versionedAssetCacheDuration.Seconds()))
