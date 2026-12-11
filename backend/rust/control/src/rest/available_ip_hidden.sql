-- Page-only visibility. Recent failures are candidates, not a verdict.
WITH probes AS MATERIALIZED (
    SELECT p.id,p.mode,CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END AS port,
           make_interval(secs=>2.0*{PROBE_WINDOW}) AS max_gap, {PROBE_ONLINE} AS online
    FROM latency_probes p WHERE p.enabled
), quorum AS (
    SELECT count(*) AS needed,max(max_gap) AS longest_gap FROM probes
    HAVING count(*) >= 4 AND bool_and(online)
), candidates AS MATERIALIZED (
    -- One bounded time-index range. An older success does not veto a later
    -- confirmed outage; the per-probe check below starts at the NEWEST sample.
    SELECT r.ip
    FROM quorum q
    JOIN latency_probe_results r ON r.checked_at > now()-q.longest_gap AND r.checked_at <= now()
    JOIN probes p ON p.id=r.probe_id AND p.mode=r.mode AND p.port=r.tcp_port
    WHERE NOT r.success AND r.checked_at > now()-p.max_gap
    GROUP BY r.ip,q.needed HAVING count(DISTINCT p.id)=q.needed
)
SELECT COALESCE(array_agg(host(t.ip)), ARRAY[]::text[])
FROM candidates t JOIN available_ip_snapshot s ON s.ip=t.ip
WHERE NOT EXISTS (
    SELECT 1 FROM probes p
    WHERE NOT (
        SELECT count(*) >= 4 AND COALESCE(max(event_at)-min(event_at) >= interval '60 seconds',false)
        FROM (
            SELECT event_at,bool_or(any_success OR newer_count>1 OR newer-event_at>p.max_gap OR seen>128)
                OVER (ORDER BY ts DESC) AS stopped
            FROM (
                SELECT ts,event_at,any_success,lag(event_at) OVER newest AS newer,
                       lag(n) OVER newest AS newer_count,sum(n) OVER newest AS seen
                FROM (
                    -- A tied success wins irrespective of arrival order. An
                    -- all-failed duplicate may start a run, not extend one.
                    -- Compare raw instants for duration and gaps, never rounded milliseconds.
                    SELECT ts,max(checked_at) AS event_at,bool_or(success) AS any_success,count(*) AS n
                    FROM (
                        SELECT checked_at,date_trunc('milliseconds',checked_at) AS ts,success
                        FROM latency_probe_results
                        WHERE probe_id=p.id AND ip=t.ip AND mode=p.mode AND tcp_port=p.port
                          AND checked_at <= now()
                          -- A fresh latest plus three allowed gaps suffices
                          -- (each configured max_gap is greater than 60s).
                          AND checked_at >= date_trunc('milliseconds',now()-4*p.max_gap)
                        -- Inspect 128 reports; one sentinel disqualifies a
                        -- millisecond split by the cap, never proves failure.
                        ORDER BY checked_at DESC,id DESC LIMIT 129
                    ) raw GROUP BY ts
                ) millis
                WINDOW newest AS (ORDER BY ts DESC)
            ) adjacent
        ) streak WHERE stopped IS NOT TRUE
    )
)
