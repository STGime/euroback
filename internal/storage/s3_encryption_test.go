package storage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestEnableDefaultEncryption pins the SSE-ONE request (AES256 as the
// bucket default), the read-back, and the handling of servers without
// bucket encryption.
func TestEnableDefaultEncryption(t *testing.T) {
	const on = `<?xml version="1.0" encoding="UTF-8"?><ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`
	const empty = `<?xml version="1.0" encoding="UTF-8"?><ServerSideEncryptionConfiguration></ServerSideEncryptionConfiguration>`
	errXML := func(code string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>x</Message></Error>`
	}
	for _, tc := range []struct {
		name      string
		putStatus int
		putBody   string
		getBody   string
		wantErr   bool
		wantGet   bool
	}{
		{"enabled and read back", http.StatusOK, "", on, false, true},
		{"not on after enabling", http.StatusOK, "", empty, true, true},
		{"not implemented is accepted", http.StatusNotImplemented, errXML("NotImplemented"), "", false, false},
		{"access denied fails", http.StatusForbidden, errXML("AccessDenied"), "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var putBody string
			gets := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := r.URL.Query()["encryption"]; !ok || r.URL.Path != "/b" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				switch r.Method {
				case http.MethodPut:
					b, _ := io.ReadAll(r.Body)
					putBody = string(b)
					w.WriteHeader(tc.putStatus)
					_, _ = w.Write([]byte(tc.putBody))
				case http.MethodGet:
					gets++
					_, _ = w.Write([]byte(tc.getBody))
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			c, err := NewS3Client(srv.URL, "fr-par", "key", "secret")
			if err != nil {
				t.Fatal(err)
			}
			err = c.EnableDefaultEncryption(context.Background(), "b")
			if tc.wantErr != (err != nil) {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if !strings.Contains(putBody, "<SSEAlgorithm>AES256</SSEAlgorithm>") {
				t.Errorf("PutBucketEncryption body has no AES256 default: %s", putBody)
			}
			if tc.wantGet != (gets == 1) {
				t.Errorf("GetBucketEncryption calls = %d, want read-back %v", gets, tc.wantGet)
			}
		})
	}
}

func TestIsScaleway(t *testing.T) {
	for ep, want := range map[string]bool{
		"https://s3.fr-par.scw.cloud": true,
		"https://S3.NL-AMS.SCW.CLOUD": true,
		"http://localhost:3900":       false,
		"http://garage:3900":          false,
	} {
		if got := (&S3Client{endpoint: ep}).isScaleway(); got != want {
			t.Errorf("isScaleway(%q) = %v, want %v", ep, got, want)
		}
	}
}
