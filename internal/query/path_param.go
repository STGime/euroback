package query

import (
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
)

// pathParam returns a decoded URL path parameter (a table name, row id or
// function name), and false when the decoded value can't be a Postgres text
// value (a NUL byte or invalid UTF-8) — the handlers answer 400 for that
// instead of letting the query fail with a 500.
//
// chi routes on r.URL.RawPath when net/url keeps one, which happens when the
// request escapes a byte Go's own path escaping wouldn't (`:`, `@`, `/`, `,`,
// `+`, `;`, `$`, `=`, …; JavaScript's encodeURIComponent escapes all of
// them). The parameter then comes back still escaped, and a row whose id
// contains `:` was looked up as `…%3A…` and never found. Without RawPath chi
// returns the already-decoded URL.Path, so decoding again would corrupt an id
// that contains a literal `%`. Decode only in the first case — the same rule
// as storage's extractWildcardKey. Callers keep validating the decoded value
// (identifier rules, platform-table checks), never the escaped one.
func pathParam(r *http.Request, name string) (string, bool) {
	v := chi.URLParam(r, name)
	if r.URL.RawPath != "" {
		if decoded, err := url.PathUnescape(v); err == nil {
			v = decoded
		}
	}
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
		return "", false
	}
	return v, true
}
