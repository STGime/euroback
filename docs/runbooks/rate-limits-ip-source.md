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
  itself is discarded — **for requests that came through nginx**.
- The gateway's first middleware, `clientip.IngressRealIP`, decides which
  forwarding headers to believe:
  - `True-Client-IP` is always dropped (our ingress never sets it).
  - nginx adds `X-Eurobase-Ingress: <INGRESS_PROXY_SECRET>` to every request
    it forwards. With the right value the request came through the ingress:
    `RemoteAddr` becomes nginx's `X-Real-IP` and `X-Forwarded-For` stays.
  - Without it (a request sent to the gateway from inside the cluster) and
    with `INGRESS_PROXY_ENFORCE=true`, `X-Forwarded-For`, `X-Real-IP` and
    `Forwarded` are removed: the TCP peer is the client.
  - The header is removed before anything else sees it, so it never reaches
    handlers, logs or edge functions.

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

The controller ConfigMap holds three keys in production; check after any
change to it that all three are still there:

```sh
kubectl -n ingress-nginx get cm ingress-nginx-controller \
  -o go-template='{{range $k, $v := .data}}{{$k}}{{"\n"}}{{end}}'
# log-format-upstream
# proxy-set-headers
# use-proxy-protocol
```

`log-format-upstream` keeps query strings out of the access log (keys and
tokens can travel as `?apikey=` / `?token=`); its value is the one in
`deploy/k8s/nginx-ingress-config.yaml`. Restore it with a single-key patch
of that value if it's missing.

With the annotation on every port, the Service's `status.loadBalancer.ingress[].ipMode`
is `Proxy`: traffic from inside the cluster to our public addresses
(cert-manager's HTTP-01 self-check, pods calling `*.eurobase.app`) goes out
through the load balancer and gets the header too. With `VIP`, kube-proxy
would short-cut it to nginx without the header and it would fail.

## The ingress header (`X-Eurobase-Ingress`)

Settings:

| Where | Setting |
|---|---|
| Secret `eurobase/eurobase-secrets` | `INGRESS_PROXY_SECRET` (≥ 32 bytes, random; the gateway refuses to start with a shorter one) |
| ConfigMap `ingress-nginx/ingress-custom-headers` | `X-Eurobase-Ingress: <same value>` |
| ConfigMap `ingress-nginx/ingress-nginx-controller` | `proxy-set-headers: "ingress-nginx/ingress-custom-headers"` |
| Gateway env (`deploy/k8s/gateway.yaml`) | `INGRESS_PROXY_ENFORCE: "true"` once the log is clean |

Rollout, without downtime:

1. Deploy the gateway code (no secret yet): it only drops `True-Client-IP`.
2. Generate one value (never print it) and put it in both places: the
   ingress ConfigMap first (nginx starts sending the header; the gateway
   ignores and removes it), then `eurobase-secrets` and restart the gateway.
   It now logs `request with forwarding headers did not come through the
   ingress` (sampled, with the peer and path) for requests that carry
   forwarding headers without the secret, and still uses them.
3. When the log shows no legitimate internal caller, set
   `INGRESS_PROXY_ENFORCE=true` and deploy. (Done: steps 1–2 on
   2026-11-28, one hour without any untrusted request; enforcement in
   `deploy/k8s/gateway.yaml`.)

**If nginx stops sending the header while enforcing** (the ConfigMap
`ingress-custom-headers` or the `proxy-set-headers` key lost, a value
mismatch), every request counts as not coming through the ingress: all
clients share nginx's address for rate limits (widespread 429s), audit
entries get nginx's address, and OAuth redirect URLs fall back to `http`
(sign-in with Google/GitHub/... fails for every project). The gateway logs
`request with forwarding headers did not come through the ingress`
continuously. **First aid:**

```sh
kubectl -n eurobase set env deployment/gateway INGRESS_PROXY_ENFORCE=false
```

then restore the nginx setting (both keys) and set it back to `true`
(or deploy, which applies `deploy/k8s/gateway.yaml`).

**Rebuilding the cluster:** `INGRESS_PROXY_SECRET` must exist in
`eurobase-secrets` (the gateway refuses to start with enforcement on
and no secret) and the same value in `ingress-nginx/ingress-custom-headers`.

Rotating the value, without a gap:

**Order matters:** never change the nginx value before the gateway
accepts the new one.

1. Put the current value in `INGRESS_PROXY_SECRET_PREVIOUS` and the new one
   in `INGRESS_PROXY_SECRET`; restart the gateway (it accepts both).
2. Put the new value in the ingress ConfigMap.
3. Remove `INGRESS_PROXY_SECRET_PREVIOUS`; restart the gateway.

**Where the value is visible:** the ConfigMap and nginx's rendered config.
nginx sends the header to every backend behind it (console, MCP server,
gateway); none of them may log or forward incoming headers, and no Ingress
may point at a third-party or ExternalName backend. The gateway removes it
before anything else, and never forwards `x-eurobase-*` headers to edge
functions. Keep the controller's log verbosity below `--v=2` (higher levels
log config diffs, which would ship the value to the log store).

**Who can talk to nginx directly:** nginx believes the first PROXY header
on a connection. Only the load balancer may send one:

- set `proxy-real-ip-cidr` in the controller ConfigMap to the load
  balancer's source address (the address nginx saw before PROXY protocol,
  `172.16.0.5` on the private network), so a PROXY header from anyone else
  doesn't become the client address;
- the Service's NodePorts must not be reachable from the internet (checked
  closed from outside on 2026-11-28; Kapsule's security group);
- edge functions can't reach private addresses
  (`deploy/k8s/functions-networkpolicy.yaml`), so they can't reach nginx
  except through the load balancer.

Checking: from a pod inside the cluster, a request to
`http://gateway.eurobase.svc:8080/...` with `X-Forwarded-For: 203.0.113.9`
must not show `203.0.113.9` in the rate-limit keys (see the checks below).

## Turning on PROXY protocol (as done on 2026-11-28)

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
