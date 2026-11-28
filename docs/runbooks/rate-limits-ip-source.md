# Runbook: client IP addresses (PROXY protocol) and per-IP rate limits

## How the client address reaches the gateway

```
client ──TCP──▶ Scaleway load balancer ──PROXY v2 + TCP──▶ ingress-nginx ──HTTP──▶ gateway
```

- The Scaleway load balancer is a TCP proxy: without help, nginx sees the
  load balancer's own address (172.16.x.x) as the client.
- Since **2026-11-28** the load balancer sends a **PROXY protocol v2** header
  in front of every connection, and nginx reads it. nginx's `$remote_addr`
  is then the real client.
- nginx (`use-forwarded-headers: "false"`) ignores any `X-Forwarded-For` the
  client sent and writes its own, with exactly one entry: the real client.
- The gateway takes the client address from that entry with
  `internal/clientip` (`FromRequest(r, trustProxy=true, hops=1)`): the
  rightmost entry, the one nginx wrote. Anything a client puts in the header
  itself is discarded — **for requests that came through nginx**. Requests
  that reach the gateway another way (from inside the cluster) carry
  whatever header the caller set; until the gateway only trusts the header
  on requests from the ingress, keep that in mind before trusting it in
  more places (see "Projects' apps" below).

## The two settings (both live only in the cluster)

| Where | Setting |
|---|---|
| Service `ingress-nginx/ingress-nginx-controller` | annotation `service.beta.kubernetes.io/scw-loadbalancer-proxy-protocol-v2: "*"` (all ports) |
| ConfigMap `ingress-nginx/ingress-nginx-controller` | `use-proxy-protocol: "true"` |

**Both sides must match.** If nginx expects the header and the load balancer
doesn't send it (or the other way round), every new connection fails. CI
doesn't manage these resources. `deploy/k8s/nginx-ingress-config.yaml`
lists `use-proxy-protocol: "true"` too, but **don't apply that whole file**:
it also switches to TLS 1.3 only and HSTS preload, a separate decision.
Change single keys with `kubectl patch`.
**Reinstalling or upgrading ingress-nginx (Helm values, a new Service) must
keep both settings.**

With the annotation on every port, the Service's `status.loadBalancer.ingress[].ipMode`
is `Proxy`: traffic from inside the cluster to our public addresses
(cert-manager's HTTP-01 self-check, pods calling `*.eurobase.app`) goes out
through the load balancer and gets the header too. With `VIP`, kube-proxy
would short-cut it to nginx without the header and it would fail.

## Turning it on (as done on 2026-11-28)

Apply both right after each other; expect a few seconds of failed
connections while the load balancer and nginx switch (it was 3–6 s):

```sh
kubectl -n ingress-nginx annotate --overwrite svc ingress-nginx-controller \
  service.beta.kubernetes.io/scw-loadbalancer-proxy-protocol-v2='*'
kubectl -n ingress-nginx patch cm ingress-nginx-controller --type merge \
  -p '{"data":{"use-proxy-protocol":"true"}}'
```

## Rolling back

**First** raise the platform per-IP limits below (revert to the
product-wide values: signup 60/h, challenges 300/min, reset and resend
60/h — a code change and a deploy). Without that, every console signup,
reset and resend in the product shares the per-IP budget as soon as the
load balancer stops passing client addresses.

Then switch it off, with the same short interruption, in this order:

```sh
kubectl -n ingress-nginx patch cm ingress-nginx-controller --type json \
  -p '[{"op":"remove","path":"/data/use-proxy-protocol"}]'
kubectl -n ingress-nginx annotate svc ingress-nginx-controller \
  service.beta.kubernetes.io/scw-loadbalancer-proxy-protocol-v2-
```

## Checking it works

```sh
# 1. ipMode must be Proxy
kubectl -n ingress-nginx get svc ingress-nginx-controller \
  -o jsonpath='{.status.loadBalancer.ingress[0].ipMode}'

# 2. nginx sees real client addresses (not 172.16.x.x)
kubectl -n ingress-nginx logs deploy/ingress-nginx-controller --since=1m \
  | awk '{print $1}' | sort | uniq -c | sort -rn | head

# 3. The gateway keys on your own address, and a forged header is ignored
curl -s -o /dev/null -H 'X-Forwarded-For: 203.0.113.77' \
  https://api.eurobase.app/platform/auth/signup/challenge
kubectl -n eurobase exec redis-0 -- \
  redis-cli --scan --pattern 'ratelimit:auth:platform_signup_challenge:*'
# → shows your public address (curl -s https://api.ipify.org), never 203.0.113.77

# 4. From inside the cluster through the public hostname
kubectl -n eurobase run hairpin --rm -i --restart=Never \
  --image=curlimages/curl:8.10.1 --quiet -- \
  -s -o /dev/null -w '%{http_code}\n' https://api.eurobase.app/health   # 200

# 5. Certificates still renew
kubectl get certificate -A
```

## Limits that depend on it

Platform (console) — `internal/ratelimit/auth.go`, keyed by `clientip.ClientIP`:

| Action | Limit |
|---|---|
| Console signup | 10 accounts / hour / IP (`SignupLimit`; refused attempts give the slot back), plus 5 / day / inbox |
| Signup proof-of-work challenge | 30 / minute / IP (`SignupChallengeLimit`) |
| Console password reset | 10 / hour / IP (`PlatformForgotPasswordIPLimit`) |
| Console verification resend | 10 / hour / IP (`PlatformResendVerifyIPLimit`) |

Projects' apps (SDK auth) — keyed by `ClientIPForProject`, i.e. the
project's `rate_limits.trust_proxy` (default **off**; `trusted_proxy_hops`
default 1):

- the per-project knobs (`signup_signin_per_5min_per_ip` etc., console →
  Auth → Rate limits);
- the send ceilings `ForgotPasswordIPLimit` (60/h), `MagicLinkIPLimit`
  (300/h), `ResendVerifyIPLimit` (60/h), `PhoneOTPIPLimit` (30/h). They stay
  generous on purpose: an app's own server may call these endpoints for many
  of its users from one address.

With `trust_proxy` off these key on the connection's address — nginx's — so
all of a project's users share one counter. Turning the default on is
planned once the gateway trusts `X-Forwarded-For` only on requests that came
through the ingress.

## Privacy

With real addresses, the ingress and gateway logs and the signup consent
records (`legal_acceptances.ip`) hold users' IP addresses. The privacy
policy should say so.
