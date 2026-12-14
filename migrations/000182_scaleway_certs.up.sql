-- 000182_scaleway_certs.up.sql
-- The Scaleway database and compute rows listed SecNumCloud among their
-- certifications. Scaleway's SecNumCloud qualification is still pending,
-- so the registry (and /legal/sub-processors, the DPA's Annex 3 and the
-- per-project compliance report built from it) lists only the
-- certifications Scaleway holds: ISO 27001 and HDS.

BEGIN;

UPDATE sub_processors
   SET security_certs = array_remove(security_certs, 'SecNumCloud')
 WHERE name = 'Scaleway SAS'
   AND 'SecNumCloud' = ANY (security_certs);

COMMIT;
