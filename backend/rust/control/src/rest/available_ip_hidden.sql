-- Scope: the available-IPs list only. A missing report is not a failed report.
WITH probes AS MATERIALIZED (
    SELECT p.id,p.mode,p.tcp_port,
           {PROBE_WINDOW} AS sample_window, {PROBE_ONLINE} AS online
    FROM latency_probes p WHERE p.enabled
), quorum AS (
    SELECT count(*) AS needed FROM probes
    HAVING count(*) >= 4 AND bool_and(online)
), candidates AS MATERIALIZED (
    -- Only visit indexed histories if every enabled probe has a failure and
    -- none has a success in the rightmost calendar-minute cell.
    SELECT r.ip
    FROM quorum q CROSS JOIN probes p
    JOIN latency_probe_results r ON r.probe_id=p.id AND r.mode=p.mode
        AND r.tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
    WHERE r.checked_at >= date_trunc('minute', now())
      AND r.checked_at < date_trunc('milliseconds',now()) + interval '1 millisecond'
      AND r.checked_at > now()-make_interval(secs=>p.sample_window*2)
    GROUP BY r.ip,q.needed
    HAVING count(DISTINCT p.id)=q.needed AND NOT bool_or(r.success)
)
SELECT COALESCE(array_agg(host(t.ip)), ARRAY[]::text[])
FROM candidates t JOIN available_ip_snapshot s ON s.ip=t.ip
WHERE NOT EXISTS (
    SELECT 1 FROM probes p
    WHERE NOT (
        -- Walk the same bounded strip samples backwards. A success, duplicate
        -- millisecond or reporting gap terminates the newest failure run.
        SELECT count(*) >= 4 AND COALESCE(max(ts)-min(ts) >= interval '60 seconds',false)
        FROM (
            SELECT ts, bool_or(success OR newer<=ts OR newer-ts>make_interval(secs=>p.sample_window*2))
                OVER (ORDER BY ts DESC,id DESC ROWS UNBOUNDED PRECEDING) AS stopped
            FROM (
                SELECT id,success,ts,lag(ts) OVER (ORDER BY ts DESC,id DESC) AS newer
                FROM (
                    SELECT id,success,date_trunc('milliseconds',checked_at) AS ts
                    FROM ({STRIP_SAMPLES}) raw
                    WHERE checked_at < date_trunc('milliseconds',now()) + interval '1 millisecond'
                ) stamps
            ) adjacent
        ) streak
        WHERE stopped IS NOT TRUE
    )
)
