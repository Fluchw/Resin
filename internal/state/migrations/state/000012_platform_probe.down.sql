-- sqlite (modernc.org/sqlite v1.45.0, SQLite 3.5x) supports
-- ALTER TABLE ... DROP COLUMN (3.35+), and none of the columns added by the up
-- migration participate in an index or constraint, so a plain DROP is safe.
ALTER TABLE platforms DROP COLUMN probe_enabled;
ALTER TABLE platforms DROP COLUMN probe_url;
ALTER TABLE platforms DROP COLUMN probe_method;
ALTER TABLE platforms DROP COLUMN probe_body;
ALTER TABLE platforms DROP COLUMN probe_interval_ns;
ALTER TABLE platforms DROP COLUMN probe_max_failures;
ALTER TABLE platforms DROP COLUMN probe_code_allow_json;
ALTER TABLE platforms DROP COLUMN probe_code_deny_json;
