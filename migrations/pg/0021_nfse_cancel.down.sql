-- GERADO por scripts/gen-pg-migrations.py a partir de ../0021_nfse_cancel.down.sql — NAO EDITE A MAO.
-- Regras: BLOB->BYTEA; *_cents INTEGER->BIGINT. Veja o script para o porque.
-- 0021_nfse_cancel.down.sql — reverts 0021_nfse_cancel.up.sql.

UPDATE nfse_emissions SET status = 'authorized' WHERE status = 'cancelled';
ALTER TABLE nfse_emissions DROP COLUMN cancel_xml;
ALTER TABLE nfse_emissions DROP COLUMN cancel_reason;
ALTER TABLE nfse_emissions DROP COLUMN cancelled_at;
