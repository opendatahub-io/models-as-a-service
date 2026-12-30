-- Schema for API Key Management: 0009_add_issuer_column.up.sql
-- Description: Add issuer — the verified OIDC issuer at the time the key was minted.
--
-- 3.5.x applies this at startup and leaves schema_migrations.version at 9.
-- golang-migrate will not start a later binary that no longer contains this file.

ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS issuer TEXT NOT NULL DEFAULT '';
