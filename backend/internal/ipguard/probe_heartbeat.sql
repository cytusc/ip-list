-- A busy probe can coalesce one heartbeat only while its last contact is fresh.
UPDATE latency_probes
SET last_seen=GREATEST(last_seen,now()), heartbeat_at=GREATEST(heartbeat_at,now())
WHERE id=$1::text::uuid AND (
    heartbeat_at IS NULL OR last_seen IS NULL OR last_seen<=now()-interval '20 seconds'
    OR EXISTS (SELECT 1 FROM latency_probes WHERE id=$1::text::uuid FOR NO KEY UPDATE SKIP LOCKED)
)
