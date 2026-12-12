-- Platform-level secondary probe.
--
-- After the global latency probe has filtered the node pool, each node is
-- probed once more against the URL configured on the Platform; only nodes that
-- pass may be routed through that Platform.
--
-- probe_enabled defaults to 0, so every pre-existing Platform keeps behaving
-- exactly as before this migration (zero extra probe cost).
ALTER TABLE platforms ADD COLUMN probe_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE platforms ADD COLUMN probe_url TEXT NOT NULL DEFAULT '';
ALTER TABLE platforms ADD COLUMN probe_method TEXT NOT NULL DEFAULT 'GET';
ALTER TABLE platforms ADD COLUMN probe_body TEXT NOT NULL DEFAULT '';
ALTER TABLE platforms ADD COLUMN probe_interval_ns INTEGER NOT NULL DEFAULT 0;
ALTER TABLE platforms ADD COLUMN probe_max_failures INTEGER NOT NULL DEFAULT 3;
ALTER TABLE platforms ADD COLUMN probe_code_allow_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE platforms ADD COLUMN probe_code_deny_json TEXT NOT NULL DEFAULT '[]';
