package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const testSecret = "0123456789abcdef0123456789abcdef"

// seen runs req through IngressRealIP and returns what a handler sees.
func seen(t *testing.T, req *http.Request) (remote string, h http.Header) {
	t.Helper()
	IngressRealIP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		remote, h = RemoteAddrNoPort(r), r.Header.Clone()
	})).ServeHTTP(httptest.NewRecorder(), req)
	return remote, h
}

func setIngress(secret string, enforce bool) func() {
	oldS, oldE := ingressSecret, ingressEnforce
	ingressSecret, ingressEnforce = []byte(secret), enforce
	return func() { ingressSecret, ingressEnforce = oldS, oldE }
}

func newReq(peer string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/auth/signin", nil)
	r.RemoteAddr = peer + ":40000"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// True-Client-IP is never believed (our ingress doesn't set it), in
// every mode — before this a client could choose RemoteAddr with it.
func TestIngressRealIP_DropsTrueClientIP(t *testing.T) {
	for _, mode := range []struct {
		secret  string
		enforce bool
	}{{"", false}, {testSecret, false}, {testSecret, true}} {
		restore := setIngress(mode.secret, mode.enforce)
		remote, h := seen(t, newReq("10.0.0.9", map[string]string{
			"True-Client-IP": "203.0.113.99",
			"X-Real-IP":      "198.51.100.7",
			IngressHeader:    testSecret,
		}))
		restore()
		if remote != "198.51.100.7" || h.Get("True-Client-IP") != "" {
			t.Errorf("mode %+v: RemoteAddr %q, True-Client-IP %q; want nginx's X-Real-IP and no True-Client-IP", mode, remote, h.Get("True-Client-IP"))
		}
	}
}

// Through the ingress (right secret): RemoteAddr is the address nginx
// wrote; X-Forwarded-For stays; the secret header is gone.
func TestIngressRealIP_TrustedRequest(t *testing.T) {
	defer setIngress(testSecret, true)()
	remote, h := seen(t, newReq("10.0.0.9", map[string]string{
		"X-Real-IP":       "198.51.100.7",
		"X-Forwarded-For": "198.51.100.7",
		IngressHeader:     testSecret,
	}))
	if remote != "198.51.100.7" || h.Get("X-Forwarded-For") != "198.51.100.7" {
		t.Fatalf("RemoteAddr %q XFF %q", remote, h.Get("X-Forwarded-For"))
	}
	if h.Get(IngressHeader) != "" {
		t.Fatal("the ingress header must not reach handlers")
	}
	if got := FromRequest(newReqFrom(h, "10.0.0.9"), true, 1); got != "198.51.100.7" {
		t.Fatalf("FromRequest = %q", got)
	}
}

// Not through the ingress (no or wrong secret) while enforcing: the
// forwarding headers are dropped and the TCP peer is the client.
func TestIngressRealIP_UntrustedEnforced(t *testing.T) {
	defer setIngress(testSecret, true)()
	for _, secret := range []string{"", "wrong-value-wrong-value-wrong-val"} {
		hdr := map[string]string{
			"X-Real-IP":       "203.0.113.5",
			"X-Forwarded-For": "203.0.113.6",
			"Forwarded":       "for=203.0.113.7",
		}
		if secret != "" {
			hdr[IngressHeader] = secret
		}
		remote, h := seen(t, newReq("10.0.0.9", hdr))
		if remote != "10.0.0.9" {
			t.Errorf("secret %q: RemoteAddr %q, want the TCP peer", secret, remote)
		}
		for _, k := range []string{"X-Real-IP", "X-Forwarded-For", "Forwarded", IngressHeader} {
			if h.Get(k) != "" {
				t.Errorf("secret %q: %s still set", secret, k)
			}
		}
		if got := FromRequest(newReqFrom(h, "10.0.0.9"), true, 1); got != "10.0.0.9" {
			t.Errorf("secret %q: FromRequest = %q, want the TCP peer", secret, got)
		}
	}
}

// Log-only mode (secret set, not enforcing) and no secret at all behave
// as before: nginx's X-Real-IP is used, headers stay.
func TestIngressRealIP_NotEnforced(t *testing.T) {
	for _, secret := range []string{"", testSecret} {
		restore := setIngress(secret, false)
		remote, h := seen(t, newReq("10.0.0.9", map[string]string{
			"X-Real-IP":       "198.51.100.7",
			"X-Forwarded-For": "198.51.100.7",
		}))
		restore()
		if remote != "198.51.100.7" || h.Get("X-Forwarded-For") == "" {
			t.Errorf("secret %q: RemoteAddr %q XFF %q", secret, remote, h.Get("X-Forwarded-For"))
		}
	}
}

// An invalid X-Real-IP leaves the TCP peer.
func TestIngressRealIP_InvalidRealIP(t *testing.T) {
	defer setIngress("", false)()
	if remote, _ := seen(t, newReq("10.0.0.9", map[string]string{"X-Real-IP": "not-an-ip"})); remote != "10.0.0.9" {
		t.Fatalf("RemoteAddr %q", remote)
	}
}

func newReqFrom(h http.Header, peer string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = peer + ":40000"
	r.Header = h
	return r
}

// True-Client-IP alone (no X-Real-IP) never becomes the address, and a
// client's Forwarded never passes, in any mode.
func TestIngressRealIP_TrueClientIPAloneAndForwarded(t *testing.T) {
	for _, secret := range []string{"", testSecret} {
		restore := setIngress(secret, secret != "")
		remote, h := seen(t, newReq("10.0.0.9", map[string]string{
			"True-Client-IP": "203.0.113.99",
			"Forwarded":      "for=203.0.113.98",
			IngressHeader:    testSecret,
		}))
		restore()
		if remote != "10.0.0.9" || h.Get("Forwarded") != "" {
			t.Errorf("secret %q: RemoteAddr %q Forwarded %q", secret, remote, h.Get("Forwarded"))
		}
	}
}

// Several values of the ingress header: only the first counts, and all
// are removed.
func TestIngressRealIP_DuplicateHeaderValues(t *testing.T) {
	defer setIngress(testSecret, true)()
	for _, vals := range [][]string{{"wrong", testSecret}, {testSecret, "wrong"}} {
		r := newReq("10.0.0.9", map[string]string{"X-Real-IP": "198.51.100.7"})
		for _, v := range vals {
			r.Header.Add(IngressHeader, v)
		}
		remote, h := seen(t, r)
		want := "10.0.0.9"
		if vals[0] == testSecret {
			want = "198.51.100.7"
		}
		if remote != want || len(h.Values(IngressHeader)) != 0 {
			t.Errorf("values %q: RemoteAddr %q (want %q), header left %q", vals, remote, want, h.Values(IngressHeader))
		}
	}
}

// During a rotation the previous value is accepted too.
func TestIngressRealIP_PreviousSecret(t *testing.T) {
	defer setIngress(testSecret, true)()
	old := ingressPrev
	ingressPrev = []byte("previous-previous-previous-previ")
	defer func() { ingressPrev = old }()
	for _, v := range []string{testSecret, "previous-previous-previous-previ"} {
		if remote, _ := seen(t, newReq("10.0.0.9", map[string]string{"X-Real-IP": "198.51.100.7", IngressHeader: v})); remote != "198.51.100.7" {
			t.Errorf("value %q not accepted: RemoteAddr %q", v, remote)
		}
	}
}

// Untrusted requests also lose the scheme / host headers when enforcing.
func TestIngressRealIP_UntrustedDropsProtoHost(t *testing.T) {
	defer setIngress(testSecret, true)()
	_, h := seen(t, newReq("10.0.0.9", map[string]string{
		"X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example", "X-Forwarded-Port": "443",
	}))
	for _, k := range []string{"X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Port"} {
		if h.Get(k) != "" {
			t.Errorf("%s still set", k)
		}
	}
}
