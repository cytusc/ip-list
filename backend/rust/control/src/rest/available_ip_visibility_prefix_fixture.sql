-- Stress the SQL reader's short-prefix shortcuts. Three ordinary probes agree;
-- the fourth decides each case. Pin sub-millisecond offsets independent of now().
INSERT INTO available_ip_snapshot(ip) SELECT inet '198.19.83.0'+n FROM generate_series(1,7)n;
WITH regular(n,probe,ago_us) AS (
    SELECT n,p,ago FROM generate_series(1,7)n CROSS JOIN generate_series(1,3)p
    CROSS JOIN unnest(ARRAY[0,20000000,40000000,60000000])ago
), fourth(n,ago_us) AS (
    -- Three singleton reports, then a tied endpoint: 128 rows qualify; 129 do not.
    SELECT n,ago FROM unnest(ARRAY[1,2])n CROSS JOIN unnest(ARRAY[0,20000000,40000000])ago
    UNION ALL SELECT n,60000000 FROM unnest(ARRAY[1,2])n CROSS JOIN LATERAL generate_series(1,124+n)i
    -- With 15s reports the first four cannot qualify. An endpoint bucket
    -- spanning the exact minute cannot prove it (.3); one ending on it can (.4).
    UNION ALL SELECT n,ago FROM unnest(ARRAY[3,4,5])n CROSS JOIN unnest(ARRAY[0,15000000,30000000,45000000])ago
    UNION ALL SELECT * FROM (VALUES (3,59999900),(3,60000100),(3,80000000),
                                    (4,60000000),(4,60000100),(4,80000000),
                                    (5,59999000),(5,60001000)) v(n,ago_us)
    -- The first four fit inside a minute, but a later gap is 106s + 1us (.6)
    -- or exactly 106s (.7). Compare raw timestamps, not rounded buckets.
    UNION ALL SELECT n,ago FROM unnest(ARRAY[6,7])n CROSS JOIN unnest(ARRAY[0,10000000,20000000,30000000])ago
    UNION ALL SELECT * FROM (VALUES (6,136000001),(7,136000000)) v(n,ago_us)
), reports(n,probe,ago_us) AS (
    SELECT * FROM regular UNION ALL SELECT n,4,ago_us FROM fourth
)
INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,success,checked_at)
SELECT p.id,inet '198.19.83.0'+r.n,p.mode,CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END,false,
       date_trunc('milliseconds',now())-interval '1 second'+interval '500 us'-r.ago_us*interval '1 us'
FROM reports r JOIN latency_probes p ON p.name='fixture-'||r.probe;
