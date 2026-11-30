-- 000167_mailbox_org_sub_processor.down.sql
DELETE FROM service_dependencies WHERE eurobase_feature = 'support';
DELETE FROM sub_processors WHERE name = 'mailbox.org' AND service = 'Business email';
