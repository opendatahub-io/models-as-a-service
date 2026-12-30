-- Schema for API Key Management: 0008_add_display_name_column.up.sql
-- Description: Add display_name — the caller's display name at the time the key was minted.
--
-- 3.5.x applies this at startup and records schema version 8. Keep the file so a
-- database already at version 9 can start, and so ADD COLUMN is a no-op when the
-- column is already present.

ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';
