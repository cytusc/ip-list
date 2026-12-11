-- Synthetic rows only. 1 and 21 are hidden amongst page boundaries; 24 needs
-- five tightly spaced samples to reach a minute. Every other IP must stay.
INSERT INTO latency_probes(id,name,token_hash,last_seen,heartbeat_at,mode,tcp_port)
SELECT ('00000000-0000-4000-8000-00000000000'||n)::uuid,'fixture-'||n,decode('0'||n,'hex'),
       now(),now(),CASE WHEN n=4 THEN 'tcp' ELSE 'icmp' END,8443
FROM generate_series(1,4) n;
INSERT INTO available_ip_snapshot(ip,country,provider,protocols,checks)
SELECT inet '198.19.82.0'+n,CASE WHEN n IN (1,21,24) THEN 'ZZ' ELSE 'HK' END,
       CASE WHEN n IN (1,21,24) THEN 'hidden-only' ELSE 'visible' END,ARRAY['grpc'],
       jsonb_build_array(jsonb_build_object('protocol','grpc','checked_at',now(),'delay_ms',15,
           'node_id','00000000-0000-4000-8000-000000000010','node_name','fixture'))
FROM generate_series(1,24) n;

WITH cases(n,ago,ok,wrong_port) AS (
  -- fourth probe: success (even high latency), stale, fewer than 4, <60s,
  -- a gap, duplicate JS milliseconds, wrong port, no current-minute report,
  -- 128-row cap, future timestamps, and high-frequency sustained outage.
  SELECT n,unnest(offsets),false,false FROM (VALUES
    (1,ARRAY[60000,40000,20000,0]), (21,ARRAY[60000,40000,20000,0]),
    (5,ARRAY[300000,280000,260000,240000]),
    (6,ARRAY[80000,40000,0]), (7,ARRAY[59999,40000,20000,0]),
    (8,ARRAY[150000,20000,10000,0]), (9,ARRAY[80000,40000,20000,20000,0]),
    (12,ARRAY[60001,40001,20001,1]), (14,ARRAY[-60000,-80000,-100000,-120000]),
    (24,ARRAY[60000,45000,30000,15000,0])
  ) AS sets(n,offsets)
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
  CROSS JOIN unnest(ARRAY[1,3,4,5,6,7,8,9,10,11,12,13,14,21,24]) n
  CROSS JOIN unnest(ARRAY[60000,40000,20000,0]) ago
)
INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at)
SELECT p.id,inet '198.19.82.0'+r.n,p.mode,
       CASE WHEN wrong_port THEN 443 WHEN p.mode='tcp' THEN 8443 ELSE 0 END,
       CASE WHEN r.ok THEN 500 ELSE 0 END,r.ok,date_trunc('minute',now())-r.ago*interval '1 ms'
FROM reports r JOIN latency_probes p ON p.name='fixture-'||r.probe;
