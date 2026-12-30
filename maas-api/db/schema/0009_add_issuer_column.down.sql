-- 0009_add_issuer_column.down.sql
-- Rollback for 0009_add_issuer_column.up.sql.
ALTER TABLE api_keys DROP COLUMN IF EXISTS issuer;
