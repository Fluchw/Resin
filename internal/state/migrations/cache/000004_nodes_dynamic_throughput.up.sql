-- Persist the downstream throughput EWMA so the Platform min_throughput_kbps
-- floor survives a resin restart.
--
-- Without this column the estimate lived only in memory: every restart reset it
-- to "no sample", and because nodes without a sample are intentionally kept
-- (low-traffic nodes never move a large body), the floor silently stopped
-- filtering until traffic rebuilt the estimates.
--
-- Default 0 means "no sample yet", which is exactly the pre-migration behavior.
ALTER TABLE nodes_dynamic ADD COLUMN throughput_ewma_kbps_bits INTEGER NOT NULL DEFAULT 0;
