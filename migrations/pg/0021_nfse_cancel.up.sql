-- GERADO por scripts/gen-pg-migrations.py a partir de ../0021_nfse_cancel.up.sql — NAO EDITE A MAO.
-- Regras: BLOB->BYTEA; *_cents INTEGER->BIGINT. Veja o script para o porque.
-- 0021_nfse_cancel.up.sql — cancelamento de NFS-e (evento 101101).
--
-- WHAT: nfse_emissions gains when and why the NFS-e was cancelled, and the event
-- document the Sefin returned. status takes the new value 'cancelled'.
--
-- Reversibility: 0021_nfse_cancel.down.sql drops the columns and puts the
-- cancelled rows back to 'authorized', the only value the previous binary knows
-- for an issued NFS-e. The cancellation itself lives in the government's base.

ALTER TABLE nfse_emissions ADD COLUMN cancelled_at TEXT NOT NULL DEFAULT '';
ALTER TABLE nfse_emissions ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE nfse_emissions ADD COLUMN cancel_xml BYTEA;
