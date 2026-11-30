-- 000167_mailbox_org_sub_processor.up.sql
-- Add mailbox.org (Heinlein Hosting GmbH, Germany) as a sub-processor:
-- Eurobase's own mailboxes (support, contact, security, legal) moved
-- there. Support correspondence can contain customer data, so it is
-- listed for every project under the always-on 'support' feature.

BEGIN;

INSERT INTO sub_processors (name, legal_entity, country, country_code, jurisdiction, service, purpose, data_categories, data_subjects, transfer_mechanism, security_certs, dpa_url, privacy_url, cloud_act_risk, active)
VALUES (
    'mailbox.org',
    'Heinlein Hosting GmbH',
    'Germany',
    'DE',
    'EU',
    'Business email',
    'Hosts Eurobase''s own mailboxes (support, contact, security and legal correspondence)',
    ARRAY['email_addresses', 'display_name', 'email_content', 'attachments'],
    'Customers and anyone who writes to Eurobase',
    'none',
    ARRAY['ISO 27001', 'BSI C5 Type 1'],
    NULL,
    'https://mailbox.org/en/data-protection',
    false,
    true
)
ON CONFLICT DO NOTHING;

INSERT INTO service_dependencies (eurobase_feature, sub_processor_id, required)
SELECT 'support', id, true FROM sub_processors WHERE name = 'mailbox.org' AND service = 'Business email'
ON CONFLICT DO NOTHING;

COMMIT;
