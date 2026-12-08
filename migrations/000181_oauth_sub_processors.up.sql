-- 000181_oauth_sub_processors.up.sql
-- Sign in with Apple, Microsoft and LinkedIn are offered to projects next
-- to Google and GitHub, but only those two were in the sub-processor
-- registry. Like them, these providers are engaged only for a project
-- that switches the provider on for its own app users (opt-in features,
-- compliance.OptInFeatures).

BEGIN;

INSERT INTO sub_processors (name, legal_entity, country, country_code, jurisdiction, service, purpose, data_categories, data_subjects, transfer_mechanism, security_certs, dpa_url, privacy_url, cloud_act_risk, active)
SELECT v.* FROM (VALUES
    ('Apple Inc.', 'Apple Inc.', 'United States', 'US', 'US', 'oauth_apple',
     'Sign in with Apple for end-users of the customer''s application (sign-in only)',
     ARRAY['email_addresses', 'display_name'], 'End-users who choose Apple sign-in',
     'EU-US Data Privacy Framework', ARRAY[]::text[], NULL::text,
     'https://www.apple.com/legal/privacy/', true, true),
    ('Microsoft Corporation', 'Microsoft Corporation', 'United States', 'US', 'US', 'oauth_microsoft',
     'Sign in with Microsoft for end-users of the customer''s application (sign-in only)',
     ARRAY['email_addresses', 'display_name'], 'End-users who choose Microsoft sign-in',
     'EU-US Data Privacy Framework', ARRAY[]::text[], NULL::text,
     'https://privacy.microsoft.com/privacystatement', true, true),
    ('LinkedIn', 'LinkedIn Corporation', 'United States', 'US', 'US', 'oauth_linkedin',
     'Sign in with LinkedIn for end-users of the customer''s application (sign-in only)',
     ARRAY['email_addresses', 'display_name', 'profile_picture'], 'End-users who choose LinkedIn sign-in',
     'EU-US Data Privacy Framework', ARRAY[]::text[], NULL::text,
     'https://www.linkedin.com/legal/privacy-policy', true, true)
) AS v(name, legal_entity, country, country_code, jurisdiction, service, purpose, data_categories, data_subjects, transfer_mechanism, security_certs, dpa_url, privacy_url, cloud_act_risk, active)
WHERE NOT EXISTS (SELECT 1 FROM sub_processors s WHERE s.service = v.service);

INSERT INTO service_dependencies (eurobase_feature, sub_processor_id, required)
SELECT s.service, s.id, false
  FROM sub_processors s
 WHERE s.service IN ('oauth_apple', 'oauth_microsoft', 'oauth_linkedin')
   AND NOT EXISTS (SELECT 1 FROM service_dependencies d WHERE d.sub_processor_id = s.id AND d.eurobase_feature = s.service);

COMMIT;
