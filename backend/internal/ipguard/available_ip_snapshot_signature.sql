WITH pool AS (
 SELECT p.ip,p.config_hash,p.delay_ms,p.checked_at,COALESCE(o.country,l.country,'') AS country
 FROM node_ip_pool p
 LEFT JOIN ip_location_overrides o ON o.ip=p.ip
 LEFT JOIN dns_ip_locations l ON l.ip=p.ip AND l.policy_version=3
 WHERE p.protocol='grpc' AND p.available AND family(p.ip)=4
   AND p.certificate->>'status' IN ('passed','not_required')
   AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)
), registry(rel) AS (
 VALUES ('networks'::regclass),('asns'::regclass),('asn_prefixes'::regclass)
)
SELECT concat_ws('|',count(*),COALESCE(bit_xor(hash_record_extended(
 ROW(ip,config_hash,delay_ms,checked_at,country),0)),0),
 COALESCE((SELECT md5(string_agg(h,',' ORDER BY h)) FROM (
   SELECT DISTINCT md5(share_uri) AS h FROM nodes WHERE enabled AND share_uri<>''
 ) n),''),
 (SELECT array_agg(ARRAY[rel::oid::bigint,pg_relation_filenode(rel)::bigint,
    pg_stat_get_tuples_inserted(rel),pg_stat_get_tuples_updated(rel),pg_stat_get_tuples_deleted(rel)] ORDER BY rel)
  FROM registry),
 extract(epoch FROM pg_postmaster_start_time()),current_setting('track_counts'))
FROM pool
