#!/usr/bin/env bash
# Prints the NetworkPolicy functions-free-platform-db: the Free runner pool
# (app: functions-free) may connect to the platform database at the address
# of DATABASE_URL_FUNCTION_RUNNER in eurobase-secrets, and nowhere else on
# that port. The address isn't kept in the repository, so CI generates the
# policy at deploy time:
#
#   scripts/k8s/functions-free-db-policy.sh | kubectl apply -f -
#
# Never prints the URL or its credentials, only the host's IP addresses and
# the port inside the policy. Fails (non-zero, nothing printed) if the value
# is missing or can't be parsed / resolved.
set -euo pipefail
NS=${NS:-eurobase}

url_b64=$(kubectl -n "$NS" get secret eurobase-secrets -o jsonpath='{.data.DATABASE_URL_FUNCTION_RUNNER}')
[ -n "$url_b64" ] || { echo "functions-free-db-policy: DATABASE_URL_FUNCTION_RUNNER not set" >&2; exit 1; }

printf '%s' "$url_b64" | base64 -d | python3 -c '
import ipaddress, socket, sys, urllib.parse
u = urllib.parse.urlparse(sys.stdin.read().strip())
host, port = u.hostname, u.port or 5432
if not host:
    sys.exit("functions-free-db-policy: no host in DATABASE_URL_FUNCTION_RUNNER")
try:
    ips = sorted({ai[4][0] for ai in socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)})
except OSError as e:
    sys.exit("functions-free-db-policy: cannot resolve the database host: %s" % e.strerror)
if not ips:
    sys.exit("functions-free-db-policy: the database host has no IPv4 address")
for ip in ips:
    ipaddress.IPv4Address(ip)
blocks = "\n".join("        - ipBlock:\n            cidr: %s/32" % ip for ip in ips)
print("""apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: functions-free-platform-db
  namespace: eurobase
spec:
  podSelector:
    matchLabels:
      app: functions-free
  policyTypes:
    - Egress
  egress:
    - to:
%s
      ports:
        - protocol: TCP
          port: %d""" % (blocks, port))
'
