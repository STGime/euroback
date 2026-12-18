package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestEncryptObjects pins the per-object rewrite: encrypted objects are
// skipped, missing ones count as done, a copy refused because the object
// changed (412) is checked again, and the copy carries the ETag just
// read, SSE AES256 and the COPY metadata directive.
func TestEncryptObjects(t *testing.T) {
	var mu sync.Mutex
	encrypted := map[string]bool{"/b/enc": true}
	preconditionFails := map[string]int{"/b/busy": 1}
	copies := map[string]http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/b/gone" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("ETag", `"etag-`+strings.TrimPrefix(r.URL.Path, "/b/")+`"`)
			w.Header().Set("Content-Length", "3")
			if encrypted[r.URL.Path] {
				w.Header().Set("x-amz-server-side-encryption", "AES256")
			}
		case http.MethodPut:
			if r.Header.Get("x-amz-copy-source") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if preconditionFails[r.URL.Path] > 0 {
				preconditionFails[r.URL.Path]--
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>PreconditionFailed</Code><Message>x</Message></Error>`))
				return
			}
			copies[r.URL.Path] = r.Header.Clone()
			encrypted[r.URL.Path] = true
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult><ETag>"new"</ETag></CopyObjectResult>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c, err := NewS3Client(srv.URL, "fr-par", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	rewritten, already, err := c.forEachKey(context.Background(), []string{"plain", "enc", "gone", "busy", "a b/é+1.pdf"},
		func(ctx context.Context, key string) (bool, error) { return c.encryptObject(ctx, "b", key) })
	if err != nil {
		t.Fatal(err)
	}
	if rewritten != 3 || already != 2 {
		t.Errorf("rewritten=%d already=%d, want 3 and 2", rewritten, already)
	}
	h, ok := copies["/b/plain"]
	if !ok {
		t.Fatalf("no copy of plain; copies: %v", copies)
	}
	if got := h.Get("x-amz-copy-source-if-match"); got != `"etag-plain"` {
		t.Errorf("if-match %q", got)
	}
	if got := h.Get("x-amz-server-side-encryption"); got != "AES256" {
		t.Errorf("sse %q", got)
	}
	if got := h.Get("x-amz-metadata-directive"); got != "COPY" {
		t.Errorf("metadata directive %q", got)
	}
	if got := h.Get("x-amz-copy-source"); got != "b/plain" {
		t.Errorf("copy source %q", got)
	}
	if h, ok := copies["/b/a b/é+1.pdf"]; !ok {
		t.Errorf("no copy of the unicode key; copies: %v", copies)
	} else if got := h.Get("x-amz-copy-source"); got != "b/a%20b%2F%C3%A9%2B1.pdf" {
		t.Errorf("copy source %q", got)
	}
	if _, ok := copies["/b/busy"]; !ok {
		t.Error("busy wasn't copied after the 412")
	}
}

// Servers other than Scaleway (local / CI) are left as they are.
func TestEncryptExistingObjects_NotScaleway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))
	defer srv.Close()
	c, err := NewS3Client(srv.URL, "fr-par", "key", "secret")
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.EncryptExistingObjects(context.Background(), "b")
	if err != nil || res.Objects != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}
