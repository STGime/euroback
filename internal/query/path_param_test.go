package query

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestPathParam_DecodesOnce(t *testing.T) {
	r := chi.NewRouter()
	r.Get("/v1/db/{table}/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(pathParam(r, "table") + "|" + pathParam(r, "id")))
	})

	cases := []struct {
		path string
		want string
	}{
		{"/v1/db/t/a-b", "t|a-b"},
		{"/v1/db/t/a:b", "t|a:b"},
		// encodeURIComponent output: chi routes on RawPath and would
		// otherwise hand over the escaped form.
		{"/v1/db/t/a%3Ab", "t|a:b"},
		{"/v1/db/t/user%40example.com", "t|user@example.com"},
		{"/v1/db/t/a%2Fb", "t|a/b"},
		{"/v1/db/t/a%2Cb%2Bc%3Dd", "t|a,b+c=d"},
		{"/v1/db/my%3Atable/1", "my:table|1"},
		// No RawPath: chi already decoded once; must not decode twice.
		{"/v1/db/t/a%20b", "t|a b"},
		{"/v1/db/t/%C3%A4b", "t|äb"},
		{"/v1/db/t/50%2520pct", "t|50%20pct"},
		// RawPath set and a literal percent in the id.
		{"/v1/db/t/a%3A50%2520pct", "t|a:50%20pct"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", c.path, rec.Code)
			continue
		}
		if got := rec.Body.String(); got != c.want {
			t.Errorf("%s: got %q, want %q", c.path, got, c.want)
		}
	}
}
