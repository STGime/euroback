package gateway

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

// RequestTimeout is how long a request may take before its context is
// cancelled and the caller gets 504.
const RequestTimeout = 30 * time.Second

// FunctionInvokeTimeout is the same for an edge-function invocation: above
// the longest a function may run (60 s on paid plans, enforced by the
// runner) plus the gateway → runner overhead, so the runner's own timeout
// answers first. The http.Server WriteTimeout and the ingress read timeout
// must stay above it.
const FunctionInvokeTimeout = 70 * time.Second

// requestTimeout applies FunctionInvokeTimeout to edge-function invocations
// (SDK invoke and the console's Test) and RequestTimeout to everything else.
func requestTimeout(next http.Handler) http.Handler {
	short := middleware.Timeout(RequestTimeout)(next)
	long := middleware.Timeout(FunctionInvokeTimeout)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isFunctionInvokePath(r.URL.Path) {
			long.ServeHTTP(w, r)
			return
		}
		short.ServeHTTP(w, r)
	})
}

// isFunctionInvokePath matches /v1/functions/{name} and
// /platform/projects/{id}/functions/{name}/test.
func isFunctionInvokePath(p string) bool {
	if rest, ok := strings.CutPrefix(p, "/v1/functions/"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	rest, ok := strings.CutPrefix(p, "/platform/projects/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 4 && parts[0] != "" && parts[1] == "functions" && parts[2] != "" && parts[3] == "test"
}
