package query

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"
)

// Warning is advice about a request that succeeded, returned to the
// developer next to the result (e.g. a row-level-security design that is
// expensive to plan on a database of the project's own).
type Warning struct {
	Code     string `json:"code"`
	Table    string `json:"table,omitempty"`
	Estimate int64  `json:"estimate,omitempty"`
	Message  string `json:"message,omitempty"`
}

// maxHeaderWarnings is how many warnings WarningsHeader carries; the rest
// are summed up in one entry (code "more", Estimate = how many), so the
// header stays small enough for proxies' header buffers.
const maxHeaderWarnings = 3

type warningsKey struct{}

type warningSink struct {
	mu   sync.Mutex
	list []Warning
}

// WithWarnings puts a collector on ctx; handlers that return warnings to
// the developer wrap the request context with it and read Warnings(ctx)
// when they write the response.
func WithWarnings(ctx context.Context) context.Context {
	if _, ok := ctx.Value(warningsKey{}).(*warningSink); ok {
		return ctx
	}
	return context.WithValue(ctx, warningsKey{}, &warningSink{})
}

// AddWarning records w on ctx's collector; without one it is dropped.
func AddWarning(ctx context.Context, w Warning) {
	s, ok := ctx.Value(warningsKey{}).(*warningSink)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, have := range s.list {
		if have.Code == w.Code && have.Table == w.Table {
			return
		}
	}
	s.list = append(s.list, w)
}

// Warnings returns what was recorded on ctx (nil without a collector or
// warnings).
func Warnings(ctx context.Context) []Warning {
	s, ok := ctx.Value(warningsKey{}).(*warningSink)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.list) == 0 {
		return nil
	}
	return append([]Warning(nil), s.list...)
}

// WarningsHeader carries the request's warnings (a JSON array, ASCII
// only) on responses of routes wrapped with WarningsMiddleware.
const WarningsHeader = "X-Eurobase-Warnings"

// WarningsMiddleware puts a warnings collector on the request and, when
// the handler recorded any, adds them as WarningsHeader just before the
// status line is written. Handlers stay unchanged.
func WarningsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithWarnings(r.Context())
		next.ServeHTTP(&warningsWriter{ResponseWriter: w, ctx: ctx}, r.WithContext(ctx))
	})
}

type warningsWriter struct {
	http.ResponseWriter
	ctx     context.Context
	written bool
}

func (w *warningsWriter) addHeader() {
	if w.written {
		return
	}
	w.written = true
	if list := Warnings(w.ctx); len(list) > 0 {
		if b, err := json.Marshal(headerWarnings(list)); err == nil {
			w.Header().Set(WarningsHeader, asciiJSON(b))
		}
	}
}

func (w *warningsWriter) WriteHeader(status int) {
	w.addHeader()
	w.ResponseWriter.WriteHeader(status)
}

func (w *warningsWriter) Write(b []byte) (int, error) {
	w.addHeader()
	return w.ResponseWriter.Write(b)
}

// headerWarnings is what WarningsHeader carries: the largest estimates
// first, without messages (the console words them), at most
// maxHeaderWarnings plus a count of the rest.
func headerWarnings(list []Warning) []Warning {
	sorted := append([]Warning(nil), list...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Estimate > sorted[j].Estimate })
	out := make([]Warning, 0, maxHeaderWarnings+1)
	for i, w := range sorted {
		if i == maxHeaderWarnings {
			out = append(out, Warning{Code: "more", Estimate: int64(len(sorted) - maxHeaderWarnings)})
			break
		}
		w.Message = ""
		out = append(out, w)
	}
	return out
}

// Flush passes through to the underlying writer when it can flush.
func (w *warningsWriter) Flush() {
	w.addHeader()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *warningsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// asciiJSON escapes every non-ASCII rune of a JSON document as \uXXXX
// (surrogate pairs above the BMP), so it is a valid header value.
func asciiJSON(b []byte) string {
	var sb strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&sb, `\u%04x`, r)
		case r < 0x80:
			sb.WriteRune(r)
		case r > 0xffff:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&sb, `\u%04x\u%04x`, r1, r2)
		default:
			fmt.Fprintf(&sb, `\u%04x`, r)
		}
	}
	return sb.String()
}
