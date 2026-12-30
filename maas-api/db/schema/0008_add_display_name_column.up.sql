-- 0008_add_display_name_column.up.sql
-- Adds display_name: an immutable, display-only snapshot of the user's
-- human-friendly name captured at key creation time. Authorization always
-- uses the sub-based username column; display_name is never consulted for
-- access decisions. Empty string for keys minted before this column existed
-- or when the identity provider supplies no display name.
ALTER TABLE api_keys ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';
