-- 000189_gatewayapi_legal_urls.down.sql

BEGIN;

UPDATE sub_processors
   SET dpa_url     = 'https://gatewayapi.com/dpa/',
       privacy_url = 'https://gatewayapi.com/privacy/'
 WHERE name = 'GatewayAPI'
   AND dpa_url = 'https://onlinecity.io/legal-documents/gatewayapi/dpa';

COMMIT;
