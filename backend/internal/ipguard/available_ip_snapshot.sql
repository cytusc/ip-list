WITH wanted AS MATERIALIZED (
 SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM available_ip_snapshot_source
), changed AS (
 INSERT INTO available_ip_snapshot(ip,asn,provider,country,protocols,checks,last_checked_at)
 SELECT w.ip,w.asn,w.provider,w.country,w.protocols,w.checks,w.last_checked_at
 FROM wanted w LEFT JOIN available_ip_snapshot old ON old.ip=w.ip
 WHERE old.ip IS NULL OR (old.asn,old.provider,old.country,old.protocols,old.checks,old.last_checked_at)
   IS DISTINCT FROM (w.asn,w.provider,w.country,w.protocols,w.checks,w.last_checked_at)
 ON CONFLICT(ip) DO UPDATE SET asn=excluded.asn,provider=excluded.provider,country=excluded.country,
   protocols=excluded.protocols,checks=excluded.checks,last_checked_at=excluded.last_checked_at,refreshed_at=now()
 RETURNING 1
), removed AS (
 DELETE FROM available_ip_snapshot s WHERE NOT EXISTS(SELECT 1 FROM wanted w WHERE w.ip=s.ip)
 RETURNING 1
)
SELECT (SELECT count(*) FROM changed)+(SELECT count(*) FROM removed)
