WITH leases AS (
 SELECT 'vless' AS protocol,probe_id,ip,country,assigned_at,measured_at,ping_ms,urltest_ms
 FROM urltest_results WHERE batch IS NOT NULL
 UNION ALL
 SELECT 'vmess',probe_id,ip,country,assigned_at,measured_at,ping_ms,urltest_ms
 FROM vmess_urltest_results WHERE batch IS NOT NULL
), classified AS (
 SELECT protocol,country,probe_id,assigned_at,CASE
  WHEN assigned_at >= now()-interval '3 minutes' THEN 'active'
  WHEN measured_at IS NULL THEN 'expired_unreported'
  WHEN measured_at >= now()-CASE WHEN ping_ms>0 AND urltest_ms>0 THEN interval '20 hours' ELSE interval '6 hours' END THEN 'expired_reusable'
  ELSE 'expired_stale' END AS state
 FROM leases JOIN available_ip_snapshot USING(ip,country)
)
SELECT protocol,country,probe_id,state,count(*) AS leases,min(assigned_at) AS oldest_assignment
FROM classified GROUP BY protocol,country,probe_id,state ORDER BY protocol,country,probe_id,state;
