package functions

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// failOnReadBody is a request body that fails the test if anything reads it.
// It proves the upload handler rejected an unauthenticated request before
// buffering the (potentially 50 MiB) body.
type failOnReadBody struct{ t *testing.T }

func (b failOnReadBody) Read([]byte) (int, error) {
	b.t.Fatal("request body was read before the HMAC was verified")
	return 0, io.EOF
}
func (b failOnReadBody) Close() error { return nil }

// TestUpload_VerifiesBeforeReadingBody: with the content-hash header present,
// a request with a bad signature is rejected 401 WITHOUT the body being read.
// This is the DoS fix — an unauthenticated caller can't make the gateway
// allocate the body.
func TestUpload_VerifiesBeforeReadingBody(t *testing.T) {
	h := &InternalStorageHandler{hmacSecret: []byte(testStorageSecret)}

	r := httptest.NewRequest("POST", "/upload", failOnReadBody{t})
	for k, v := range makeStorageHeader("p-1", "tenant_x", "u-1", "k/0.png") {
		r.Header[k] = v
	}
	// A plausible content hash in the header, but NO valid signature.
	r.Header.Set(storageHeaderContentHash, SHA256Hex([]byte("anything")))
	r.Header.Set(storageHeaderTimestamp, "1700000000")
	r.Header.Set(storageHeaderSignature, "deadbeef") // wrong

	w := httptest.NewRecorder()
	h.upload(w, r)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d %s, want 401", w.Code, w.Body)
	}
}

// TestUpload_RejectsBodyHashMismatch: a valid signature over one hash but a
// body that hashes differently (tampered/truncated in transit) is 400, so a
// correct header can't smuggle an unsigned body past the check.
func TestUpload_RejectsBodyHashMismatch(t *testing.T) {
	h := &InternalStorageHandler{hmacSecret: []byte(testStorageSecret)}

	signedHash := SHA256Hex([]byte("the signed body"))
	body := []byte("a DIFFERENT body") // hashes to something else

	r := httptest.NewRequest("POST", "/upload", bytes.NewReader(body))
	for k, v := range makeStorageHeader("p-1", "tenant_x", "u-1", "k/0.png") {
		r.Header[k] = v
	}
	r.Header.Set(storageHeaderContentHash, signedHash)
	// Sign the canonical message over the signed hash (valid signature).
	SignStorage([]byte(testStorageSecret), r.Header, StorageOpUpload, signedHash, time.Now())

	w := httptest.NewRecorder()
	h.upload(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s, want 400 (body hash mismatch)", w.Code, w.Body)
	}
}
