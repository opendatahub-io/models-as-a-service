-- 0008_add_display_name_column.down.sql
-- Rollback for 0008_add_display_name_column.up.sql.
ALTER TABLE api_keys DROP COLUMN IF EXISTS display_name;
