-- Run as the application database owner. No probe requests or ranking writes.
BEGIN ISOLATION LEVEL REPEATABLE READ;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '30s';
SELECT pg_advisory_xact_lock(736429104);

CREATE TABLE IF NOT EXISTS entry_inventory (
 ip inet PRIMARY KEY CHECK (family(ip)=4 AND masklen(ip)=32),
 country text NOT NULL,
 first_seen_at timestamptz NOT NULL DEFAULT now(),
 last_checked_at timestamptz NOT NULL,
 checks jsonb NOT NULL,
 inactive_at timestamptz
);
CREATE TABLE IF NOT EXISTS entry_observations (
 ip inet NOT NULL REFERENCES entry_inventory(ip),
 country text NOT NULL,
 probe_id uuid NOT NULL,
 protocol text NOT NULL CHECK (protocol IN ('vless','vmess')),
 node_hash text NOT NULL,
 measured_at timestamptz NOT NULL,
 ping_ms float8,
 urltest_ms integer,
 PRIMARY KEY (ip,country,probe_id,protocol,node_hash,measured_at)
);

CREATE TEMP TABLE admitted_entries ON COMMIT DROP AS
 SELECT s.ip,s.country,s.last_checked_at,s.checks FROM available_ip_snapshot s
 WHERE family(s.ip)=4 AND s.last_checked_at IS NOT NULL
 AND NOT EXISTS (SELECT FROM ip_blacklist b WHERE b.ip=s.ip);

INSERT INTO entry_inventory AS i(ip,country,last_checked_at,checks)
 SELECT ip,country,last_checked_at,checks FROM admitted_entries
 ON CONFLICT(ip) DO UPDATE SET country=excluded.country,last_checked_at=excluded.last_checked_at,
 checks=excluded.checks,inactive_at=NULL
 WHERE i.inactive_at IS NOT NULL OR (i.country,i.last_checked_at,i.checks)
 IS DISTINCT FROM (excluded.country,excluded.last_checked_at,excluded.checks);

UPDATE entry_inventory i SET inactive_at=now()
 WHERE inactive_at IS NULL AND NOT EXISTS (SELECT FROM admitted_entries a WHERE a.ip=i.ip);

-- Keep failures too. Only an actual report advances the observation key.
INSERT INTO entry_observations(ip,country,probe_id,protocol,node_hash,measured_at,ping_ms,urltest_ms)
 SELECT u.ip,u.country,u.probe_id,u.protocol,u.node_hash,u.measured_at,u.ping_ms,u.urltest_ms
 FROM (
   SELECT ip,country,probe_id,'vless' AS protocol,node_hash,measured_at,ping_ms,urltest_ms FROM urltest_results
   UNION ALL
   SELECT ip,country,probe_id,'vmess',node_hash,measured_at,ping_ms,urltest_ms FROM vmess_urltest_results
 ) u JOIN admitted_entries USING(ip,country)
 WHERE u.measured_at<=now()
 ON CONFLICT DO NOTHING;

DO $$
BEGIN
 IF EXISTS (
   SELECT FROM admitted_entries a FULL JOIN (SELECT * FROM entry_inventory WHERE inactive_at IS NULL) i USING(ip)
   WHERE a.ip IS NULL OR i.ip IS NULL OR (a.country,a.last_checked_at,a.checks)
     IS DISTINCT FROM (i.country,i.last_checked_at,i.checks)
 ) THEN RAISE EXCEPTION 'entry inventory reconciliation failed';
 END IF;
END $$;
SELECT count(*) AS active_entries FROM admitted_entries;
COMMIT;
