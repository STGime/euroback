-- 000189_gatewayapi_legal_urls.up.sql
-- GatewayAPI moved its legal documents to its parent company's site; the
-- old gatewayapi.com/dpa/ and /privacy/ answer 404 on the public
-- sub-processor list. We send through gatewayapi.com, so the ".com" DPA.

BEGIN;

UPDATE sub_processors
   SET dpa_url     = 'https://onlinecity.io/legal-documents/gatewayapi/dpa',
       privacy_url = 'https://onlinecity.io/legal-documents/gatewayapi/privacy-policy'
 WHERE name = 'GatewayAPI'
   AND dpa_url = 'https://gatewayapi.com/dpa/';

COMMIT;
