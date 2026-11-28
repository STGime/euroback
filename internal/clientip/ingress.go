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
	ingressPrev    []byte // previous value, accepted during a rotation
	ingressEnforce bool
)

// ConfigureIngressFromEnv reads INGRESS_PROXY_SECRET (the value nginx
// sends in IngressHeader), INGRESS_PROXY_SECRET_PREVIOUS (also accepted,
// for rotating without a gap) and INGRESS_PROXY_ENFORCE ("true": drop the
// forwarding headers of requests without a right value; otherwise only
// log them). It returns the shortest configured length so the caller can
// refuse a short secret.
func ConfigureIngressFromEnv() int {
	ingressSecret = []byte(strings.TrimSpace(os.Getenv("INGRESS_PROXY_SECRET")))
	ingressPrev = []byte(strings.TrimSpace(os.Getenv("INGRESS_PROXY_SECRET_PREVIOUS")))
	ingressEnforce = strings.EqualFold(strings.TrimSpace(os.Getenv("INGRESS_PROXY_ENFORCE")), "true")
	n := len(ingressSecret)
	if len(ingressPrev) > 0 && (n == 0 || len(ingressPrev) < n) {
		n = len(ingressPrev)
	}
	return n
}

// IngressConfigured reports whether a secret is set.
func IngressConfigured() bool { return len(ingressSecret) > 0 }

func matches(got string, want []byte) bool {
	return len(want) > 0 && subtle.ConstantTimeCompare([]byte(got), want) == 1
}

// IngressEnforced reports whether requests without the ingress header
// lose their forwarding headers.
func IngressEnforced() bool { return ingressEnforce && len(ingressSecret) > 0 }

// forwardingHeaders describe the original request (client address,
// scheme, host). Only the ingress may set them; requests that didn't come
// through it lose them when enforcing.
var forwardingHeaders = []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Port"}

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
		// Never set by our ingress (nginx passes a client's Forwarded
		// through untouched), so they can only come from the caller.
		r.Header.Del("True-Client-IP")
		r.Header.Del("Forwarded")
		got := r.Header.Get(IngressHeader)
		r.Header.Del(IngressHeader)

		trusted := len(ingressSecret) == 0 || matches(got, ingressSecret) || matches(got, ingressPrev)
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
