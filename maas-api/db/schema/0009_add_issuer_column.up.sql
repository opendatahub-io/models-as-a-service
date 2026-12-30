-- 0009_add_issuer_column.up.sql
-- Adds issuer: the identity provider that issued the token used at key
-- creation time, recorded for provenance. The issuer is only observable at
-- mint time (an API key request never presents a token again), so it cannot
-- be backfilled. Keys minted before this column existed, or by tenants that
-- have not opted in to subject-claim identity, store the empty string.
-- Authorization never consults this column.
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS issuer TEXT NOT NULL DEFAULT '';
