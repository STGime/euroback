package query

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// pathParam returns a decoded URL path parameter (a table name or row id).
//
// chi routes on r.URL.RawPath when net/url keeps one, which happens when the
// request escapes a byte Go's own path escaping wouldn't (`:`, `@`, `/`, `,`,
// `+`, `;`, `$`, `=`, …; JavaScript's encodeURIComponent escapes all of
// them). The parameter then comes back still escaped, and a row whose id
// contains `:` was looked up as `…%3A…` and never found. Without RawPath chi
// returns the already-decoded URL.Path, so decoding again would corrupt an id
// that contains a literal `%`. Decode only in the first case — the same rule
// as storage's extractWildcardKey.
func pathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if r.URL.RawPath != "" {
		if decoded, err := url.PathUnescape(v); err == nil {
			return decoded
		}
	}
	return v
}
