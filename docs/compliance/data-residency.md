# Data Residency Hardening

> GDPR Art. 5(1)(f) (integrity & confidentiality), Art. 32 (security of
> processing), Schrems II / EDPB transfer-impact guidance, C5 (DE) and
> SecNumCloud (FR) baselines. Tier-1 #1 (#173).

How Eurobase's data-residency / encryption posture is enforced **in the
running system** — not in the design document — and how the customer-facing
DPA report reflects only what the runtime can prove.

## The three knobs

```
RESIDENCY_REGION      "France (Scaleway DC-PAR1 / DC-PAR2)"
ENCRYPTION_AT_REST    false
TLS_MIN               "TLS 1.2"
```

Set on the **gateway** Deployment (and any pod that renders the DPA
report — today that's the gateway only). Defaults match production, so a
missing env var renders the shipped posture. To **negate** a claim,
override explicitly: `TLS_MIN=""` makes the report say "in-transit
encryption: false". This is the truthfulness invariant — see
`internal/compliance/report.go` and `report_test.go::TestEncryptionInTransit_TiedToTLSMin`.

## What each knob asserts

### `RESIDENCY_REGION`

Human-readable jurisdiction shown in the DPA report's `data_flow.storage_location`.
Production: `"France (Scaleway DC-PAR1 / DC-PAR2)"`. Setting this to
anything other than an EU region is a sovereignty violation (CLAUDE.md
"No US cloud services permitted") and would block C5/SecNumCloud
attestation downstream.

### `ENCRYPTION_AT_REST`

An operator-set boolean that confirms every volume holding customer data
is encrypted at rest. On Scaleway this is **not automatic**: encryption
at rest is a setting per resource, and the attestation is only true when
every row below says "on".

| Resource | How it is encrypted at rest | Default on Scaleway | How to check |
| --- | --- | --- | --- |
| Managed PostgreSQL (shared cluster and dedicated instances) | Scaleway RDB encryption at rest (AES-256) | **Off.** Switched on per instance; switching it on restarts the instance | `scw rdb instance get <id>` → `encryption.enabled` |
| Object Storage (project buckets) | Server-side encryption, SSE-ONE (Scaleway-managed keys) | **Off.** Opt-in per bucket; only objects written after it is enabled are encrypted | `aws s3api get-bucket-encryption --endpoint-url https://s3.fr-par.scw.cloud` |
| Managed Redis | Not confirmed; holds rate-limit counters and short-lived data only | Unknown | Ask Scaleway |
| Kapsule control plane (etcd, Kubernetes Secrets) | Scaleway-managed; not confirmed in writing | Unknown | Ask Scaleway |

Rules:

- Dedicated databases are created with encryption on (`ensureEncrypted`
  in `internal/dbprovider`); provisioning fails rather than hand out an
  instance without it.
- The shared cluster has it on since December 2026 (switched on in a
  maintenance window; the instance restarts). A dedicated database
  created before encryption at create was added has it only once it is
  switched on the same way; check each one with the command above.
- Every project bucket gets SSE-ONE when it is created, whatever the
  plan. If that keeps failing, ops get an alert to switch it on by hand
  (the project stays up). Older buckets have it off: before December
  2026 no bucket got it, and until 18 December 2026 only buckets of
  projects with a database of their own (Pro+, Team, Legal Team) did.
- Project buckets need SSE-ONE on the bucket, plus a rewrite of objects
  uploaded before that, before storage counts as encrypted.
- Set `ENCRYPTION_AT_REST=true` only once the PostgreSQL and Object
  Storage rows are both on, checked with the commands above. Until then
  `false` is the truthful value, and the DPA report shows it.

### `TLS_MIN`

The lowest TLS version the public endpoints accept. Production accepts
**TLS 1.2 and 1.3** (ingress-nginx defaults), so the value is
`"TLS 1.2"`. `deploy/k8s/nginx-ingress-config.yaml` contains a
TLS 1.3-only setting (`ssl-protocols: "TLSv1.3"`), but that key is **not
applied** in production: only the keys listed in
`docs/runbooks/rate-limits-ip-source.md` are. Dropping TLS 1.2 would cut
off older clients and inbound webhooks, so it needs its own decision.
Change `TLS_MIN` only after checking with
`openssl s_client -connect api.eurobase.app:443 -tls1_2` (a handshake
means TLS 1.2 is still accepted).

If `TLS_MIN=""` (empty), the DPA report's `encryption_in_transit` flag
flips to **false** rather than stay aspirationally `true`. This is the
single change that converts "the report says we're encrypted in transit"
from a polite fiction in dev/staging to a runtime-grounded fact.

## DNS

DNS for `eurobase.app` moved from Cloudflare to **Scaleway DNS** on
30 November 2026 (#223). The cert-manager DNS-01 issuer for the wildcard
certificate still uses the Cloudflare solver until it is switched to
Scaleway DNS (#1034); after that, no DNS operation goes through a US
provider. DNS never carried application data, customer personal data or
backups.

## Enforcement chain

TLS and HSTS are enforced at the **nginx-ingress
controller**, not on individual Ingress resources. Per-Ingress annotations
can't set `ssl-protocols` — it's a listener-level directive. The
controller reads it from a ConfigMap.

```
                                  ┌── enforced by ──┐
                                  ▼                 │
   client ──HTTPS──▶ nginx-ingress controller ──HTTP─▶ gateway pod
                          │
                          │  reads
                          ▼
              ingress-nginx-controller ConfigMap
                  (defaults: TLS 1.2 + 1.3, HSTS 1 year,
                   includeSubDomains)
```

Don't apply `deploy/k8s/nginx-ingress-config.yaml` as a whole: it would
make TLS 1.3 the only version and add HSTS `preload`. Patch single keys,
as `docs/runbooks/rate-limits-ip-source.md` describes.

Verify:

```bash
# Accepted TLS versions
testssl.sh --protocols api.eurobase.app
# HSTS header present + 1y max-age
curl -sI https://api.eurobase.app | grep -i strict-transport-security
```

### HSTS lock-in (read before adding a subdomain)

`includeSubDomains` in the HSTS header is a strong
one-way commitment: every current and future subdomain of
`eurobase.app` MUST serve HTTPS. A browser that has ever loaded
`api.eurobase.app` will refuse plaintext on **any** subdomain for the
HSTS lifetime (1 year, renewed on every visit).

Practical consequences:

- A marketing landing on `try.eurobase.app` cannot be HTTP-only.
- A status page, a Discord redirect, a temporary debug endpoint —
  none of them can serve plaintext.
- A misconfigured cert on any future subdomain breaks the browser
  trust path for that visit.
- We are **not** on the [HSTS preload list](https://hstspreload.org)
  and the header has no `preload` directive, so there is no
  first-visit downgrade protection.

Before adding a new subdomain, confirm the ingress will terminate TLS
for it. If you need an HTTP-only subdomain for any reason, the only
escape is to host it on a different apex zone (e.g.
`status.eurobase.dev`).

## Encryption-at-rest on Scaleway

See the table above. The `deploy/terraform/main.tf` resource tags
(`encryption-at-rest:…`) are labels, not settings: they don't switch
encryption on and don't prove it is on. Use the checks in the table.

## What the DPA report shows

After this PR, the `data_flow` section of `GET
/platform/projects/{id}/compliance/dpa-report` looks like:

```json
{
  "data_flow": {
    "storage_location": "France (Scaleway DC-PAR1 / DC-PAR2)",
    "encryption_at_rest": false,
    "encryption_in_transit": true,
    "tls_min": "TLS 1.2",
    "cross_border_transfers": false
  }
}
```

`tls_min` is a new field, surfaced because auditors ask for the floor
explicitly. If the env var is unset, the field is omitted
(`omitempty`) — clients should default to "unknown".

## Operator runbook

When deploying to a new environment:

1. Set the three env vars in the gateway Deployment, each checked as
   described above (`ENCRYPTION_AT_REST` only after the PostgreSQL and
   Object Storage checks pass).
2. Set the ingress-nginx keys listed in
   `docs/runbooks/rate-limits-ip-source.md`.
3. Run `testssl.sh --protocols api.<env>` and set `TLS_MIN` to the
   lowest version it reports.
4. `curl -sI https://api.<env>/ | grep -i strict-transport-security`
   to verify HSTS.
5. Fetch `/platform/projects/<any-id>/compliance/dpa-report` and
   visually compare the `data_flow` fields with the verification
   commands above.

When a step would fail (e.g. a bucket without server-side encryption), **don't lie in the env vars** — set `ENCRYPTION_AT_REST=false` (or
`TLS_MIN=""` for a missing TLS floor) and let the report reflect reality. The whole point of #173 is that the
report is grep-able for what the runtime actually enforces, not what the
deployment doc aspired to.
