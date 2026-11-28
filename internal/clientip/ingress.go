package clientip

import (
	"crypto/subtle"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// IngressHeader is the header ingress-nginx adds to every request it
// forwards (ConfigMap proxy-set-headers), carrying a shared secret. A
// request with the right value came through the ingress, so the
// forwarding headers nginx wrote (X-Real-IP, X-Forwarded-For) describe the
// real client. Any other request — one sent to the gateway from inside the
// cluster — carries whatever forwarding headers its sender chose.
const IngressHeader = "X-Eurobase-Ingress"

// Ingress trust settings, configured once from the environment
// (ConfigureIngressFromEnv).
var (
	ingressSecret  []byte // empty: not configured
	ingressEnforce bool
)

// ConfigureIngressFromEnv reads INGRESS_PROXY_SECRET (the value nginx
// sends in IngressHeader) and INGRESS_PROXY_ENFORCE ("true": drop the
// forwarding headers of requests without the right value; otherwise only
// log them). It returns the secret's length so the caller can refuse a
// short one in production.
func ConfigureIngressFromEnv() int {
	ingressSecret = []byte(strings.TrimSpace(os.Getenv("INGRESS_PROXY_SECRET")))
	ingressEnforce = strings.EqualFold(strings.TrimSpace(os.Getenv("INGRESS_PROXY_ENFORCE")), "true")
	return len(ingressSecret)
}

// IngressEnforced reports whether requests without the ingress header
// lose their forwarding headers.
func IngressEnforced() bool { return ingressEnforce && len(ingressSecret) > 0 }

// forwardingHeaders are the headers that name a client address. Only the
// ingress may set them.
var forwardingHeaders = []string{"X-Forwarded-For", "X-Real-IP", "Forwarded"}

// IngressRealIP replaces chi's middleware.RealIP. It must be the first
// middleware, so nothing downstream sees what it removes:
//
//   - True-Client-IP is always removed: our ingress never sets it, so it
//     can only come from the client.
//   - The ingress header is always removed after reading it, so it never
//     reaches handlers, logs or forwarded requests (edge functions).
//   - A request that came through the ingress (right header value), or
//     any request while no secret is configured: RemoteAddr becomes the
//     address nginx wrote in X-Real-IP, as chi's RealIP did.
//   - A request without the right value while enforcing: the forwarding
//     headers are removed and RemoteAddr stays the TCP peer, so it can't
//     choose the address limits and audit entries see. Not enforcing: the
//     request is handled as before and logged (sampled), to find internal
//     callers before switching enforcement on.
func IngressRealIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("True-Client-IP")
		got := r.Header.Get(IngressHeader)
		r.Header.Del(IngressHeader)

		trusted := len(ingressSecret) == 0 ||
			(got != "" && subtle.ConstantTimeCompare([]byte(got), ingressSecret) == 1)
		if !trusted {
			if hasForwarding(r) {
				logUntrusted(r, ingressEnforce)
			}
			if ingressEnforce {
				for _, h := range forwardingHeaders {
					r.Header.Del(h)
				}
				next.ServeHTTP(w, r)
				return
			}
		}
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" && net.ParseIP(ip) != nil {
			r.RemoteAddr = ip
		}
		next.ServeHTTP(w, r)
	})
}

func hasForwarding(r *http.Request) bool {
	for _, h := range forwardingHeaders {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// logUntrusted logs at most one line per 10 s about requests with
// forwarding headers that didn't come through the ingress, with a count.
var untrusted struct {
	sync.Mutex
	last    time.Time
	skipped int
}

func logUntrusted(r *http.Request, enforcing bool) {
	untrusted.Lock()
	defer untrusted.Unlock()
	now := time.Now()
	if !untrusted.last.IsZero() && now.Sub(untrusted.last) < 10*time.Second {
		untrusted.skipped++
		return
	}
	slog.Warn("request with forwarding headers did not come through the ingress",
		"peer", RemoteAddrNoPort(r), "path", r.URL.Path, "dropped", enforcing,
		"also_since_last_log", untrusted.skipped)
	untrusted.last, untrusted.skipped = now, 0
}
