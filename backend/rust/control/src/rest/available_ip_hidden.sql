-- Page-only visibility. Start from the actual snapshot: the measurement index
-- can answer per probe/IP without scanning every IP's recent time range.
WITH probes AS MATERIALIZED (
    SELECT p.id,p.mode,CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END AS port,
           make_interval(secs=>2.0*{PROBE_WINDOW}) AS max_gap, {PROBE_ONLINE} AS online
    FROM latency_probes p WHERE p.enabled
), policy AS (
    SELECT count(*)>=4 AND bool_and(online) AS ready,max(max_gap) AS widest FROM probes
)
SELECT COALESCE(array_agg(host(s.ip)), ARRAY[]::text[])
FROM available_ip_snapshot s
WHERE (
    SELECT CASE WHEN NOT ready THEN false
        -- This is a read-cost limit, NOT a freshness limit. For unusually
        -- long windows, use the indexed per-IP check rather than search
        -- hours of healthy reports for one failure.
        WHEN widest>interval '5 minutes' THEN true
        -- No fresh failure anywhere implies no IP can have a failed quorum.
        -- A match is only a hint; it does not have to belong to this snapshot.
        ELSE (SELECT r.checked_at FROM latency_probe_results r
              WHERE NOT r.success AND r.checked_at>now()-policy.widest AND r.checked_at<=now()
              ORDER BY r.checked_at DESC LIMIT 1) IS NOT NULL
        END FROM policy
)
AND NOT EXISTS (
    SELECT 1 FROM probes p
    WHERE NOT (
        SELECT CASE
            -- A success among the first four raw reports precludes four newer
            -- failed instants. A repeated millisecond there ends the streak
            -- before four distinct instants; it cannot be repaired by history.
            WHEN cardinality(h.at) IS NULL OR cardinality(h.at)<4
              OR h.at[1] <= now()-p.max_gap OR true=ANY(h.ok[1:4])
              OR date_trunc('milliseconds',h.at[1])=date_trunc('milliseconds',h.at[2])
              OR date_trunc('milliseconds',h.at[2])=date_trunc('milliseconds',h.at[3])
              OR date_trunc('milliseconds',h.at[3])=date_trunc('milliseconds',h.at[4])
              OR h.at[1]-h.at[2]>p.max_gap OR h.at[2]-h.at[3]>p.max_gap
              OR h.at[3]-h.at[4]>p.max_gap THEN false
            -- The fifth row is lookahead, not evidence. A different bucket
            -- proves that no tied success (or cap-split bucket) was omitted.
            WHEN h.at[1]-h.at[4] >= interval '60 seconds'
              AND date_trunc('milliseconds',h.at[4]) IS DISTINCT FROM date_trunc('milliseconds',h.at[5])
              THEN true
            ELSE (
                -- Dense/duplicate histories: the first possible endpoint is
                -- the older of the fourth report and the one-minute mark.
                -- Include its entire millisecond. If this bucket straddles the
                -- mark it is a duplicate, so it also cuts off all older runs.
                -- No earlier prefix could have qualified. Check this one in
                -- full instead of computing a running verdict on every row.
                SELECT count(*) >= 4 AND sum(n)<=128 AND max(event_at)-min(event_at)>=interval '60 seconds'
                   AND bool_and(NOT any_success AND (newer IS NULL OR (newer_n=1 AND newer-event_at<=p.max_gap)))
                FROM (
                    SELECT *,lag(event_at) OVER newest AS newer,lag(n) OVER newest AS newer_n
                    FROM (
                        SELECT ts,max(checked_at) AS event_at,bool_or(success) AS any_success,count(*) AS n
                        FROM (
                            SELECT checked_at,date_trunc('milliseconds',checked_at) AS ts,success
                            FROM latency_probe_results
                            WHERE probe_id=p.id AND ip=s.ip AND mode=p.mode AND tcp_port=p.port
                              AND checked_at <= now()
                              AND checked_at >= (
                                  SELECT date_trunc('milliseconds',checked_at) FROM latency_probe_results
                                  WHERE probe_id=p.id AND ip=s.ip AND mode=p.mode AND tcp_port=p.port
                                    AND checked_at <= LEAST(h.at[4],h.at[1]-interval '60 seconds')
                                    AND checked_at >= date_trunc('milliseconds',now()-4*p.max_gap)
                                  ORDER BY checked_at DESC LIMIT 1
                              )
                            -- A 129th row disqualifies this prefix even if it
                            -- shares its exact timestamp with a failed row.
                            ORDER BY checked_at DESC LIMIT 129
                        ) raw GROUP BY ts
                    ) millis
                    WINDOW newest AS (ORDER BY ts DESC)
                ) adjacent
            )
        END
        FROM (
            SELECT array_agg(checked_at ORDER BY checked_at DESC) AS at,
                   array_agg(success ORDER BY checked_at DESC) AS ok
            FROM (
                SELECT checked_at,success FROM latency_probe_results
                WHERE probe_id=p.id AND ip=s.ip AND mode=p.mode AND tcp_port=p.port
                  AND checked_at <= now() AND checked_at >= date_trunc('milliseconds',now()-4*p.max_gap)
                ORDER BY checked_at DESC LIMIT 5
            ) head
        ) h
    )
)
