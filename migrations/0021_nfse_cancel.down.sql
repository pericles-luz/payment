-- 0021_nfse_cancel.down.sql — reverts 0021_nfse_cancel.up.sql.

UPDATE nfse_emissions SET status = 'authorized' WHERE status = 'cancelled';
ALTER TABLE nfse_emissions DROP COLUMN cancel_xml;
ALTER TABLE nfse_emissions DROP COLUMN cancel_reason;
ALTER TABLE nfse_emissions DROP COLUMN cancelled_at;
