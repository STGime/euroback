package cli

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

func TestSignedURLRequestBody_AsksForDownload(t *testing.T) {
	b := signedURLRequestBody("docs/a.pdf", 120)
	if b["operation"] != "download" || b["key"] != "docs/a.pdf" || b["expires_in"] != 120 {
		t.Fatalf("body = %v", b)
	}
}

func TestUploadContentType(t *testing.T) {
	for name, want := range map[string]string{
		"report.pdf":  "application/pdf",
		"PHOTO.JPG":   "image/jpeg",
		"data.json":   "application/json",
		"no-ext":      "application/octet-stream",
		"x.unknownzz": "application/octet-stream",
	} {
		if got := uploadContentType(name); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// The API reads the file part's Content-Type and filename the way
// net/http parses a multipart form; check that round trip.
func TestCreateFilePart_RoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := createFilePart(w, "/tmp/dir/Rapport été \"final\".pdf")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte("%PDF"))
	w.Close()

	req, _ := http.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	_, fh, err := req.FormFile("file")
	if err != nil {
		t.Fatal(err)
	}
	if ct := fh.Header.Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("content type %q", ct)
	}
	if !strings.HasPrefix(fh.Filename, "Rapport été") || fh.Size != 4 {
		t.Errorf("filename %q size %d", fh.Filename, fh.Size)
	}
}

// A filename with CR/LF must not break the part's headers.
func TestCreateFilePart_NewlineInName(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := createFilePart(w, "a\r\nContent-Type: text/html\r\n\r\nx.pdf")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte("%PDF"))
	w.Close()

	req, _ := http.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	_, fh, err := req.FormFile("file")
	if err != nil {
		t.Fatal(err)
	}
	if ct := fh.Header.Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("content type %q", ct)
	}
	if fh.Size != 4 {
		t.Errorf("size %d", fh.Size)
	}
}
