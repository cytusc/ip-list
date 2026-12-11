-- Synthetic only. A transaction freezes now(); anchor calendar boundaries to
-- that minute and exact freshness/gap tests to now() so no wall-clock sleeps
-- or lucky offsets are required.
INSERT INTO latency_probes(id,name,token_hash,last_seen,heartbeat_at,mode,tcp_port,interval_seconds)
SELECT ('00000000-0000-4000-8000-00000000000'||n)::uuid,'fixture-'||n,decode('0'||n,'hex'),
       now(),now(),CASE WHEN n=4 THEN 'tcp' ELSE 'icmp' END,8443,CASE WHEN n=2 THEN 30 ELSE 20 END
FROM generate_series(1,4) n;
INSERT INTO available_ip_snapshot(ip,country,provider,protocols,checks)
SELECT inet '198.19.82.0'+n,CASE WHEN n IN (1,12,17,21,24,26,27) THEN 'ZZ' ELSE 'HK' END,
       CASE WHEN n IN (1,12,17,21,24,26,27) THEN 'hidden-only' ELSE 'visible' END,ARRAY['grpc'],
       jsonb_build_array(jsonb_build_object('protocol','grpc','checked_at',now(),'delay_ms',15,
           'node_id','00000000-0000-4000-8000-000000000010','node_name','fixture'))
FROM generate_series(1,28) n;

WITH cases(n,ago,ok,wrong_port) AS (
  -- Fourth probe: stale, too few/short, gap, duplicate, wrong port, future
  -- only, 128-row cap; .12 ends 1 ms before the other probes' minute.
  SELECT n,unnest(offsets),false,false FROM (VALUES
    (1,ARRAY[60000,40000,20000,0]), (21,ARRAY[60000,40000,20000,0]),
    (5,ARRAY[300000,280000,260000,240000]),
    (6,ARRAY[80000,40000,0]), (7,ARRAY[59999,40000,20000,0]),
    (8,ARRAY[150000,20000,10000,0]), (9,ARRAY[80000,40000,20000,20000,0]),
    (12,ARRAY[60001,40001,20001,1]), (14,ARRAY[-60000,-80000,-100000,-120000]),
    (24,ARRAY[60000,45000,30000,15000,0])
  ) AS sets(n,offsets)
  UNION ALL SELECT 24,60000,false,false -- tied failures start a new run here
  UNION ALL SELECT 1,80000,true,false -- older conflict cannot block a full new run
  UNION ALL SELECT 1,80000,false,false
  UNION ALL SELECT 4,0,true,false
  UNION ALL SELECT 10,unnest(ARRAY[60000,40000,20000,0]),false,false
  UNION ALL SELECT 10,0,true,false
  UNION ALL SELECT 11,unnest(ARRAY[60000,40000,20000,0]),false,true
  UNION ALL SELECT 13,unnest(ARRAY[80000,60000,40000,20000]),false,false
  UNION ALL SELECT 13,i,false,false FROM generate_series(0,128) i
), reports AS (
  SELECT n,ago,ok,wrong_port,4 AS probe FROM cases
  UNION ALL
  SELECT n,ago,false,false,p FROM generate_series(1,3) p
  CROSS JOIN unnest(ARRAY[1,3,4,5,6,7,8,9,10,11,12,13,14,15,16,18,19,20,21,22,23,24,25,28]) n
  CROSS JOIN unnest(ARRAY[60000,40000,20000,0]) ago
  WHERE n<>3 OR p<=2 -- two failed probes alone must not hide anything
  UNION ALL
  -- All latest reports in the PREVIOUS minute: 14-17 failures spanning
  -- 302-320 seconds, with asynchronous last reports 24-32 s before rollover.
  SELECT 26,skew+i*step,false,false,p FROM (VALUES
    (1,32000,14,23250),(2,30000,15,22000),(3,27000,16,21000),(4,24000,17,20000)
  ) s(p,skew,num,step) CROSS JOIN LATERAL generate_series(0,num-1) i
)
INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
SELECT p.id,inet '198.19.82.0'+r.n,p.mode,
       CASE WHEN wrong_port THEN 443 WHEN p.mode='tcp' THEN 8443 ELSE 0 END,
       CASE WHEN r.ok THEN 500 ELSE 0 END,r.ok,date_trunc('minute',now())-r.ago*interval '1 ms'
FROM reports r JOIN latency_probes p ON p.name='fixture-'||r.probe;

-- Default freshness/gap is 106 s; probe 2 has its own 126 s. Exactly at
-- freshness is stale, but a gap of exactly the configured duration is valid.
WITH reports(n,probe,ago,ok) AS (
  SELECT n,4,unnest(offsets),false FROM (VALUES
    (16,ARRAY[424000,318000,212000,106000]),
    (17,ARRAY[423999,317999,211999,105999]),
    (18,ARRAY[358001,252000,146000,40000])
  ) AS sets(n,offsets)
  UNION ALL SELECT 17,p,ago+skew,false FROM (VALUES (1,1000),(2,123000),(3,22000)) s(p,skew)
    CROSS JOIN unnest(ARRAY[60000,40000,20000,0]) ago
  -- A success still inside freshness predates a complete NEW failure streak.
  UNION ALL SELECT 27,p,ago,ago=82000 FROM generate_series(1,4) p
    CROSS JOIN unnest(ARRAY[82000,76000,56000,36000,16000]) ago
  UNION ALL SELECT 19,4,ago,false FROM unnest(ARRAY[60000,40000,20000,0]) ago
)
INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
SELECT p.id,inet '198.19.82.0'+r.n,CASE WHEN n=19 THEN 'icmp' ELSE p.mode END,
       CASE WHEN n<>19 AND p.mode='tcp' THEN p.tcp_port ELSE 0 END,
       CASE WHEN r.ok THEN 500 ELSE 0 END,r.ok,now()-r.ago*interval '1 ms'
FROM reports r JOIN latency_probes p ON p.name='fixture-'||r.probe;

-- A contradictory millisecond cannot supply the 60s endpoint in either
-- order (.15/.20), even when the conflict straddles the 128-row cap (.28).
-- A sample one microsecond after the as-of time cannot complete .22's run.
WITH fourth(n,ts,ok) AS (
  SELECT n,date_trunc('milliseconds',now())-ago*interval '1 ms',false
  FROM unnest(ARRAY[15,20]) n CROSS JOIN unnest(ARRAY[40000,20000,0]) ago
  UNION ALL SELECT n,date_trunc('milliseconds',now())-interval '60s'+us*interval '1 us',ok
  FROM (VALUES (15,0,true),(15,200,false),(20,0,false),(20,200,true),
               (28,0,true),(28,200,false)) c(n,us,ok)
  UNION ALL SELECT 28,date_trunc('milliseconds',now())-i*interval '1 ms',false
    FROM generate_series(0,126)i
  UNION ALL SELECT 22,now()-ago*interval '1 ms',false FROM unnest(ARRAY[60000,40000,20000]) ago
  UNION ALL SELECT 22,now()+interval '1 us',false
  -- Millisecond buckets would round .23's 59.9993s up and .25's excessive
  -- 106.0006s gap down. Neither is a valid continuous minute.
  UNION ALL SELECT 23,date_trunc('milliseconds',now())-interval '900 us'-ago*interval '1 us',false
    FROM unnest(ARRAY[0,20000000,40000000,59999300]) ago
  UNION ALL SELECT 25,date_trunc('milliseconds',now())-interval '100 us'-ago*interval '1 us',false
    FROM unnest(ARRAY[0,10000000,20000300,126000900]) ago
)
INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
SELECT p.id,inet '198.19.82.0'+n,p.mode,p.tcp_port,CASE WHEN ok THEN 500 ELSE 0 END,ok,ts
FROM fourth CROSS JOIN latency_probes p WHERE p.name='fixture-4';
