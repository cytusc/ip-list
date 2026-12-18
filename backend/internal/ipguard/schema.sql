-- The projection view below reads node_ip_pool and networks, and this script
-- alters column types on both. Postgres refuses those ALTERs while a dependent
-- view exists, so the view is dropped first and recreated later in this script.
DROP VIEW IF EXISTS available_ip_snapshot_source;

CREATE TABLE IF NOT EXISTS users (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  username varchar(64) NOT NULL UNIQUE,
  password_hash text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS nodes (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name varchar(80) NOT NULL UNIQUE,
  address varchar(253) NOT NULL,
  port integer NOT NULL DEFAULT 8080 CHECK (port BETWEEN 1 AND 65535),
  enabled boolean NOT NULL DEFAULT true,
  description varchar(500) NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (address, port)
);

CREATE TABLE IF NOT EXISTS networks (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name varchar(80) NOT NULL,
  cidr cidr NOT NULL,
  enabled boolean NOT NULL DEFAULT true,
  description varchar(500) NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (cidr)
);

-- Individual addresses excluded from all proxy and CF scans.
CREATE TABLE IF NOT EXISTS ip_blacklist (
  ip inet PRIMARY KEY,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- Existing installations: run -init again; existing data is preserved.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS share_uri text NOT NULL DEFAULT '';
ALTER TABLE nodes DROP CONSTRAINT IF EXISTS nodes_address_port_key;
CREATE UNIQUE INDEX IF NOT EXISTS nodes_manual_address_port_key
  ON nodes(address,port) WHERE share_uri = '';

-- A pool may be shared only while an enabled node still has its tested configuration.
CREATE TABLE IF NOT EXISTS node_ip_pool (
 protocol varchar(32) NOT NULL,
 ip inet NOT NULL,
 available boolean NOT NULL,
 delay_ms integer NOT NULL,
 checked_at timestamptz NOT NULL,
 PRIMARY KEY(protocol,ip)
);

ALTER TABLE node_ip_pool ADD COLUMN IF NOT EXISTS config_hash varchar(32) NOT NULL DEFAULT '';
ALTER TABLE node_ip_pool ADD COLUMN IF NOT EXISTS certificate jsonb NOT NULL DEFAULT '{}'::jsonb;
-- On existing installations, retire node_ip_pool_available_idx with
-- DROP INDEX CONCURRENTLY outside this startup transaction.
-- B-tree equality indexes cannot accelerate subnet membership via <<= ANY.
CREATE INDEX IF NOT EXISTS node_ip_pool_ip_range_idx ON node_ip_pool USING gist(ip inet_ops);
-- Per-network progress counts scan this 482k-row table by protocol+IP range. The
-- narrow partial index avoids repeated heap fetches better than the wider
-- (protocol,ip) primary-key index.
CREATE INDEX IF NOT EXISTS node_ip_pool_grpc_ip_idx ON node_ip_pool(ip) WHERE protocol='grpc';
-- Keep the minute snapshot probe selective when most scan results are unavailable.
CREATE INDEX IF NOT EXISTS node_ip_pool_snapshot_idx ON node_ip_pool(ip)
  WHERE protocol='grpc' AND available AND family(ip)=4 AND certificate->>'status' IN ('passed','not_required');
-- checkedScanIPsSince returns every checked address in one network. This
-- partial covering index keeps the range scan and the active-config join
-- index-only instead of fetching thousands of pool heap rows.
CREATE INDEX IF NOT EXISTS node_ip_pool_checked_idx ON node_ip_pool(ip) INCLUDE(config_hash, checked_at)
  WHERE protocol='grpc' AND (NOT available OR certificate->>'status' IN ('passed','not_required'));
CREATE INDEX IF NOT EXISTS node_ip_pool_certificate_invalid_idx ON node_ip_pool(ip,(certificate->>'server_name')) WHERE certificate->>'status'='invalid';
CREATE INDEX IF NOT EXISTS node_ip_pool_certificate_page_idx ON node_ip_pool(checked_at DESC,ip,protocol) INCLUDE(config_hash) WHERE certificate->>'status'='invalid';
-- This table is updated continuously by scans. Keep free space for HOT updates
-- and vacuum earlier than the global 20% dead-tuple threshold so index-only
-- range counts do not repeatedly hit the heap.
ALTER TABLE node_ip_pool SET (
  fillfactor=90,
  autovacuum_vacuum_scale_factor=0.02,
  autovacuum_vacuum_threshold=1000,
  autovacuum_analyze_scale_factor=0.05
);
-- A /24 is marked dead after a complete ping prefilter gets no response from
-- any of its 256 addresses, or after every address in it was tested by a
-- connectivity round while at least one other address succeeded. Active dead
-- prefixes are skipped by later scans and become eligible for a retry after
-- seven days.
CREATE TABLE IF NOT EXISTS dead_prefixes (
 cidr cidr PRIMARY KEY CHECK (family(cidr::inet)=4 AND masklen(cidr)=24),
 protocol varchar(32) NOT NULL DEFAULT '',
 fail_count integer NOT NULL DEFAULT 0,
 first_failed_at timestamptz NOT NULL DEFAULT now(),
 last_failed_at timestamptz NOT NULL DEFAULT now(),
 retry_at timestamptz NOT NULL DEFAULT now() + interval '7 days',
 enabled boolean NOT NULL DEFAULT true,
 reason varchar(200) NOT NULL DEFAULT '整段 /24 连通失败'
);
CREATE INDEX IF NOT EXISTS dead_prefixes_active_idx ON dead_prefixes(retry_at) WHERE enabled;
CREATE TABLE IF NOT EXISTS available_ip_speed_tests (
 ip inet PRIMARY KEY,
 duration_ms bigint NOT NULL DEFAULT 0,
 speed_mib_s double precision NOT NULL DEFAULT 0,
 checked_at timestamptz NOT NULL,
 success boolean NOT NULL
);ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS last_success_at timestamptz;
ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS measurement_engine text NOT NULL DEFAULT 'legacy';
ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS real_latency_ms integer;
ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS first_http_ms integer;
ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS reused_http_ms integer;
ALTER TABLE available_ip_speed_tests ADD COLUMN IF NOT EXISTS failure_kind text NOT NULL DEFAULT '';
UPDATE available_ip_speed_tests SET last_success_at=checked_at WHERE success AND last_success_at IS NULL;
CREATE INDEX IF NOT EXISTS nodes_enabled_config_hash_idx ON nodes((md5(share_uri))) WHERE enabled;
CREATE OR REPLACE VIEW node_grpc_samples AS
 SELECT DISTINCT share_uri,md5(share_uri) AS config_hash FROM nodes
 WHERE enabled AND share_uri ~ '^(vless|trojan)://'
 AND substring(share_uri FROM '[?&]type=([^&#]+)')='grpc';

-- Dedicated samples override business TLS samples for publishing checks.
CREATE TABLE IF NOT EXISTS node_test_samples (
 name text PRIMARY KEY, share_uri text NOT NULL, enabled boolean NOT NULL DEFAULT true
);
CREATE OR REPLACE VIEW node_proxy_samples AS
 WITH samples AS (
  SELECT share_uri FROM node_test_samples WHERE enabled
  UNION ALL
  SELECT share_uri FROM nodes WHERE enabled AND NOT EXISTS(SELECT 1 FROM node_test_samples WHERE enabled)
 )
 SELECT DISTINCT share_uri,md5(share_uri) AS config_hash FROM samples
 WHERE share_uri ~ '^(vless|trojan)://'
 AND substring(share_uri FROM '[?&]type=([^&#]+)') IN ('grpc','ws','xhttp','httpupgrade')
 AND (share_uri LIKE 'trojan://%' OR substring(share_uri FROM '[?&]security=([^&#]+)')='tls');

CREATE TABLE IF NOT EXISTS ip_health_recovery (
 pool text NOT NULL, ip inet NOT NULL, samples_hash text NOT NULL,
 checked_at timestamptz NOT NULL, ready boolean NOT NULL, state jsonb NOT NULL,
 PRIMARY KEY(pool,ip)
);

CREATE TABLE IF NOT EXISTS node_ip_health (
 ip inet PRIMARY KEY,
 samples_hash varchar(32) NOT NULL,
 status text NOT NULL CHECK (status IN ('passed','failed','unknown')),
 checked_at timestamptz NOT NULL,
 reason text NOT NULL DEFAULT ''
);
ALTER TABLE node_ip_health ADD COLUMN IF NOT EXISTS delay_ms double precision;

CREATE OR REPLACE VIEW node_ip_evidence AS
 SELECT p.* FROM node_ip_pool p WHERE family(p.ip)=4 AND (NOT p.available OR p.certificate->>'status' IN ('passed','not_required')) AND NOT EXISTS (
  SELECT 1 FROM node_ip_pool bad WHERE bad.ip=p.ip AND bad.certificate->>'status'='invalid'
  AND (p.protocol<>'grpc' OR bad.protocol='grpc')
  AND bad.certificate->>'server_name'=p.certificate->>'server_name'
  AND EXISTS(SELECT 1 FROM nodes n WHERE n.enabled AND n.share_uri<>'' AND md5(n.share_uri)=bad.config_hash)
 ) AND EXISTS (
  SELECT 1 FROM nodes n WHERE n.enabled AND n.share_uri<>'' AND md5(n.share_uri)=p.config_hash
 );

-- Raw scan evidence remains available for retries; only fresh, complete checks
-- may advertise a shared gRPC IP as currently usable.
CREATE OR REPLACE VIEW current_node_ip_pool AS
 SELECT p.* FROM node_ip_evidence p WHERE p.protocol<>'grpc' OR NOT p.available OR EXISTS (
  SELECT 1 FROM node_ip_health h WHERE h.ip=p.ip AND h.status='passed'
  AND h.checked_at>now()-interval '15 minutes'
  AND h.samples_hash=(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples)
  AND EXISTS(SELECT 1 FROM ip_health_recovery r WHERE r.pool='node' AND r.ip=p.ip
   AND r.samples_hash=h.samples_hash AND r.ready AND r.checked_at=h.checked_at)
 );

-- Named client probes report direct ICMP latency for currently available IPs.
CREATE TABLE IF NOT EXISTS latency_probes (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 name varchar(80) NOT NULL UNIQUE,
 token_hash bytea NOT NULL UNIQUE,
 interval_seconds integer NOT NULL DEFAULT 20 CHECK (interval_seconds BETWEEN 15 AND 86400),
 timeout_ms integer NOT NULL DEFAULT 1000 CHECK (timeout_ms BETWEEN 250 AND 10000),
 concurrency integer NOT NULL DEFAULT 64 CHECK (concurrency BETWEEN 1 AND 512),
 interface_name varchar(100) NOT NULL DEFAULT '',
 enabled boolean NOT NULL DEFAULT true,
 last_seen timestamptz,
 created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS heartbeat_at timestamptz;
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS region varchar(80) NOT NULL DEFAULT '';
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS token_encrypted bytea;
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS deployment_platform text NOT NULL DEFAULT 'darwin';
CREATE TABLE IF NOT EXISTS urltest_results (
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 ip inet NOT NULL,
 country varchar(2) NOT NULL,
 node_hash text NOT NULL,
 batch uuid,
 assigned_at timestamptz NOT NULL,
 measured_at timestamptz,
 ping_ms double precision,
 urltest_ms integer,
 PRIMARY KEY(probe_id,ip)
);
CREATE TABLE IF NOT EXISTS vmess_urltest_results (
 LIKE urltest_results INCLUDING ALL,
 FOREIGN KEY(probe_id) REFERENCES latency_probes(id) ON DELETE CASCADE
);
ALTER TABLE urltest_results ADD COLUMN IF NOT EXISTS last_quality_attempt jsonb;
ALTER TABLE vmess_urltest_results ADD COLUMN IF NOT EXISTS last_quality_attempt jsonb;
CREATE TABLE IF NOT EXISTS latency_probe_results (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 ip inet NOT NULL,
 delay_ms double precision NOT NULL DEFAULT 0 CHECK (delay_ms BETWEEN 0 AND 60000),
 success boolean NOT NULL,
 checked_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS route_quality (
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 ip inet NOT NULL CHECK (family(ip)=4 AND masklen(ip)=32),
 protocol text NOT NULL CHECK (protocol IN ('vless','vmess')),
 node_hash text NOT NULL,
 measured_at timestamptz NOT NULL DEFAULT now(),
 recheck_requested boolean NOT NULL DEFAULT false,
 paired smallint NOT NULL CHECK (paired BETWEEN 3 AND 5),
 ping_p50_ms float8 NOT NULL CHECK (ping_p50_ms>0),
 ping_p95_ms float8 NOT NULL CHECK (ping_p95_ms BETWEEN ping_p50_ms AND 60000),
 urltest_p50_ms float8 NOT NULL CHECK (urltest_p50_ms>0),
 urltest_p95_ms float8 NOT NULL CHECK (urltest_p95_ms BETWEEN urltest_p50_ms AND 60000),
 gap_p50_ms float8 NOT NULL CHECK (gap_p50_ms>=0),
 gap_p95_ms float8 NOT NULL CHECK (gap_p95_ms BETWEEN gap_p50_ms AND 60000),
 downloads smallint NOT NULL CHECK (downloads BETWEEN 0 AND 3),
 speed_mib_s float8 CHECK (speed_mib_s>0 AND speed_mib_s<'Infinity'::float8),
 CHECK ((downloads=0)=(speed_mib_s IS NULL)),
 PRIMARY KEY(probe_id,protocol,ip,node_hash)
);
ALTER TABLE route_quality ADD COLUMN IF NOT EXISTS http_204_at timestamptz;
-- Same-template bounded AB/BA measurements, kept separate from legacy speeds.
CREATE TABLE IF NOT EXISTS preferred_download_trials (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 protocol text NOT NULL CHECK (protocol IN ('vless','vmess')),
 country varchar(2) NOT NULL,
 node_hash text NOT NULL,
 ip_a inet NOT NULL,
 ip_b inet NOT NULL CHECK (ip_a<>ip_b),
 source text NOT NULL,
 budget_day date NOT NULL DEFAULT ((now() AT TIME ZONE 'UTC')::date),
 leased_at timestamptz NOT NULL DEFAULT now(),
 completed_at timestamptz,
 samples jsonb,
 a_state text,
 b_state text,
 stopped_for_limit boolean NOT NULL DEFAULT false,
 UNIQUE(probe_id,protocol,country,budget_day)
);
CREATE INDEX IF NOT EXISTS preferred_download_budget_idx ON preferred_download_trials(probe_id,budget_day);
CREATE INDEX IF NOT EXISTS latency_probe_results_time_idx
 ON latency_probe_results(checked_at);
CREATE TABLE IF NOT EXISTS website_probe_results (
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 ip inet NOT NULL,
 target_url text NOT NULL,
 success boolean NOT NULL,
 delay_ms double precision NOT NULL CHECK(delay_ms BETWEEN 0 AND 60000),
 http_status integer NOT NULL,
 error_kind text NOT NULL,
 checked_at timestamptz NOT NULL,
 PRIMARY KEY(probe_id,target_url,ip,checked_at)
);
CREATE INDEX IF NOT EXISTS website_probe_results_time_idx ON website_probe_results(checked_at);
DO $$
BEGIN
 IF to_regclass('ip_results') IS NULL THEN
  RETURN;
 END IF;
 INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash)
 SELECT DISTINCT ON (protocol,ip) protocol,ip,available,delay_ms,checked_at,config_hash FROM (
 SELECT CASE WHEN protocol='grpc' OR protocol LIKE '%/%' THEN protocol ELSE 'vless/'||protocol END AS protocol,
 ip,available,delay_ms,checked_at,node_id,config_hash FROM ip_results
 ) legacy ORDER BY protocol,ip,checked_at DESC,node_id
 ON CONFLICT(protocol,ip) DO UPDATE SET available=excluded.available,
 delay_ms=excluded.delay_ms,checked_at=excluded.checked_at,config_hash=excluded.config_hash
 WHERE node_ip_pool.checked_at<excluded.checked_at
 OR (node_ip_pool.checked_at=excluded.checked_at AND node_ip_pool.config_hash='');
END $$;

-- One DNS policy; ownership and history survive restarts and domain changes.
CREATE TABLE IF NOT EXISTS dns_settings (
 id boolean PRIMARY KEY DEFAULT true CHECK(id),
 config jsonb NOT NULL DEFAULT '{"domain":"9929.kdns.fr","provider":"cloudflare","enabled":false,"interval_seconds":300,"ttl":300,"max_ips":10,"window_minutes":5,"min_success_percent":90,"probe_id":"","protocol":""}',
 requested text NOT NULL DEFAULT '',
 running boolean NOT NULL DEFAULT false,
 next_run_at timestamptz NOT NULL DEFAULT now(),
 report jsonb NOT NULL DEFAULT '{}'
);
INSERT INTO dns_settings(id) VALUES(true) ON CONFLICT DO NOTHING;
ALTER TABLE dns_settings ALTER COLUMN config SET DEFAULT '{"domain":"9929.kdns.fr","provider":"cloudflare","enabled":false,"interval_seconds":300,"ttl":300,"max_ips":10,"window_minutes":5,"min_success_percent":90,"probe_id":"","protocol":""}';
-- Move existing installs off the expiring reiiv.com default to the
-- Cloudflare-hosted 9929.kdns.fr zone. This migration changes only the stored
-- domain/provider; neither old nor new DNS records are touched here.
UPDATE dns_settings SET config=jsonb_set(jsonb_set(config,'{domain}','"9929.kdns.fr"',true),'{provider}','"cloudflare"',true)
 WHERE COALESCE(config->>'domain','') IN ('reiiv.com','9929.kdns.fr');
UPDATE dns_settings SET config=jsonb_set(config,'{min_success_percent}','90')
 WHERE COALESCE((config->>'min_success_percent')::int,0)=0;
CREATE TABLE IF NOT EXISTS dns_managed_records (
  zone_id text NOT NULL,
 domain text NOT NULL,
 name text NOT NULL,
 type text NOT NULL,
 PRIMARY KEY(domain,zone_id,name,type)
);
CREATE TABLE IF NOT EXISTS dns_sync_runs (
 id bigserial PRIMARY KEY,
 started_at timestamptz NOT NULL DEFAULT now(),
 report jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS dns_ip_locations (
 ip inet PRIMARY KEY,
 country varchar(2) NOT NULL,
 checked_at timestamptz NOT NULL DEFAULT now()
);

-- Version automatic decisions independently from durable manual corrections.
ALTER TABLE dns_ip_locations ADD COLUMN IF NOT EXISTS policy_version integer NOT NULL DEFAULT 0;
ALTER TABLE dns_ip_locations ADD COLUMN IF NOT EXISTS location jsonb NOT NULL DEFAULT '{}'::jsonb;
CREATE TABLE IF NOT EXISTS ip_location_overrides (
 ip inet PRIMARY KEY,
 country varchar(2) NOT NULL,
 region varchar(200) NOT NULL DEFAULT '',
 city varchar(200) NOT NULL DEFAULT '',
 updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS cf_targets (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 name varchar(100) NOT NULL,
 url text NOT NULL UNIQUE,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS cf_results (
 target_id uuid NOT NULL REFERENCES cf_targets(id) ON DELETE CASCADE,
 ip inet NOT NULL,
 available boolean NOT NULL,
 delay_ms integer NOT NULL,
 http_status integer NOT NULL,
 checked_at timestamptz NOT NULL,
 PRIMARY KEY(target_id,ip)
);

-- CF domains are probe samples; their results feed one independent IP pool.
-- Keep legacy per-domain rows so upgrading preserves the original data.
CREATE TABLE IF NOT EXISTS cf_ip_pool (
 ip inet PRIMARY KEY,
 available boolean NOT NULL,
 delay_ms integer NOT NULL,
 http_status integer NOT NULL,
 checked_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS cf_ip_pool_ip_range_idx ON cf_ip_pool USING gist(ip inet_ops);

-- Per-domain view of one unified CF scan: which IPs answered this domain, and
-- how each round went, so the domain page can report its own availability.
ALTER TABLE cf_targets ADD COLUMN IF NOT EXISTS last_checked_at timestamptz;
CREATE TABLE IF NOT EXISTS cf_target_rounds (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 target_id uuid NOT NULL REFERENCES cf_targets(id) ON DELETE CASCADE,
 started_at timestamptz NOT NULL,
 finished_at timestamptz NOT NULL,
 total integer NOT NULL,
 success integer NOT NULL,
 status varchar(16) NOT NULL
);
CREATE INDEX IF NOT EXISTS cf_target_rounds_target_idx ON cf_target_rounds(target_id,finished_at DESC);
-- Domains scanned before the round table keep a usable "last checked" time.
UPDATE cf_targets t SET last_checked_at=s.last_checked
FROM (SELECT target_id,max(checked_at) AS last_checked FROM cf_results GROUP BY target_id) s
WHERE s.target_id=t.id AND (t.last_checked_at IS NULL OR t.last_checked_at<s.last_checked);
INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at)
 SELECT DISTINCT ON (ip) ip,available,delay_ms,http_status,checked_at
 FROM cf_results ORDER BY ip,checked_at DESC,target_id
 ON CONFLICT(ip) DO UPDATE SET available=excluded.available,
 delay_ms=excluded.delay_ms,http_status=excluded.http_status,checked_at=excluded.checked_at
 WHERE cf_ip_pool.checked_at<excluded.checked_at;

ALTER TABLE networks ADD COLUMN IF NOT EXISTS asn varchar(12) NOT NULL DEFAULT '';
ALTER TABLE networks ALTER COLUMN asn TYPE varchar(255);
ALTER TABLE networks ADD COLUMN IF NOT EXISTS provider varchar(100) NOT NULL DEFAULT '';
-- Holder names from some registries exceed 100 characters; the extra room keeps
-- the provider label readable instead of silently truncated.
ALTER TABLE networks ALTER COLUMN provider TYPE varchar(200);
-- WHOIS allocation metadata is distinct from the operator and IP geolocation.
ALTER TABLE networks ADD COLUMN IF NOT EXISTS registry_country varchar(2) NOT NULL DEFAULT '';
ALTER TABLE networks ADD COLUMN IF NOT EXISTS registry_holder varchar(200) NOT NULL DEFAULT '';

-- ASN 管理：添加 ASN 后从 RIPEstat 获取概况与宣告前缀，仅保留 IPv4，
-- 并按 MaxMind 归属地区拆分为可浏览的卡片。地区缓存按 /12 块保存，
-- 重复同步或添加同一地区的其他 ASN 时无需再次请求。
CREATE TABLE IF NOT EXISTS asns (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  asn_number bigint NOT NULL UNIQUE CHECK (asn_number BETWEEN 1 AND 4294967295),
  name varchar(80) NOT NULL DEFAULT '',
  holder varchar(200) NOT NULL DEFAULT '',
  registry varchar(32) NOT NULL DEFAULT '',
  registry_country varchar(2) NOT NULL DEFAULT '',
  registered_on varchar(10) NOT NULL DEFAULT '',
  announced boolean NOT NULL DEFAULT false,
  prefix_count integer NOT NULL DEFAULT 0 CHECK (prefix_count >= 0),
  address_count bigint NOT NULL DEFAULT 0 CHECK (address_count >= 0),
  region_count integer NOT NULL DEFAULT 0 CHECK (region_count >= 0),
  description varchar(500) NOT NULL DEFAULT '',
  last_error varchar(500) NOT NULL DEFAULT '',
  synced_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE asns ADD COLUMN IF NOT EXISTS registry_country varchar(2) NOT NULL DEFAULT '';
ALTER TABLE asns ADD COLUMN IF NOT EXISTS region_countries text[] NOT NULL DEFAULT '{}';
CREATE INDEX IF NOT EXISTS asns_page_idx ON asns(created_at DESC,id DESC);
CREATE TABLE IF NOT EXISTS asn_prefixes (
  asn_id uuid NOT NULL REFERENCES asns(id) ON DELETE CASCADE,
  prefix cidr NOT NULL CHECK (family(prefix::inet)=4),
  country varchar(2) NOT NULL DEFAULT '',
  city varchar(100) NOT NULL DEFAULT '',
  PRIMARY KEY(asn_id,prefix)
);
CREATE INDEX IF NOT EXISTS asn_prefixes_country_idx ON asn_prefixes(asn_id,country,prefix);
-- 可用 IP 快照按 IP 反查最长前缀（ip <<= prefix）时用这个 GiST 索引；
-- 没有它时每次刷新都会退化成对 asn_prefixes 的全表扫描。
CREATE INDEX IF NOT EXISTS asn_prefixes_prefix_gist_idx ON asn_prefixes USING gist(prefix inet_ops);

-- ASN 地区后台测试按最多 4096 个地址切成独立批次，避免一次展开整段 ASN
-- 网段。source_hash 仅在所选地区前缀变化时重建分片，保留已扫描进度。
CREATE TABLE IF NOT EXISTS asn_region_scan_chunks (
  asn_id uuid NOT NULL REFERENCES asns(id) ON DELETE CASCADE,
  cidr cidr NOT NULL CHECK (family(cidr::inet)=4),
  country varchar(2) NOT NULL DEFAULT '',
  last_scan_at timestamptz,
  last_job_id text NOT NULL DEFAULT '',
  PRIMARY KEY(asn_id,cidr)
);
ALTER TABLE asn_region_scan_chunks ADD COLUMN IF NOT EXISTS last_ping_skip_at timestamptz;
ALTER TABLE asn_region_scan_chunks ADD COLUMN IF NOT EXISTS ping_started_at timestamptz;
ALTER TABLE asn_region_scan_chunks ADD COLUMN IF NOT EXISTS ping_completed_at timestamptz;
CREATE TABLE IF NOT EXISTS asn_ping_candidates (
  asn_id uuid NOT NULL,
  cidr cidr NOT NULL,
  ip inet NOT NULL CHECK (family(ip)=4 AND masklen(ip)=32 AND ip <<= cidr),
  last_ping_at timestamptz NOT NULL,
  PRIMARY KEY(asn_id,cidr,ip),
  FOREIGN KEY(asn_id,cidr) REFERENCES asn_region_scan_chunks(asn_id,cidr) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS asn_region_scan_chunks_due_idx
  ON asn_region_scan_chunks(asn_id,last_scan_at);
CREATE TABLE IF NOT EXISTS asn_region_scan_state (
  asn_id uuid PRIMARY KEY REFERENCES asns(id) ON DELETE CASCADE,
  source_hash text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now()
);
-- 已有可用 IP 的 /24 是历史响应前缀（TASS 里的 responsive prefix）。
-- 它们比随机 /20 分片更可能继续出现可用 IP；调度优先扫这些 /24，
-- 再扫包含它们的 /20 分片，最后才回退到全量分片轮转。
CREATE TABLE IF NOT EXISTS asn_region_scan_seed_targets (
  config_hash varchar(32) NOT NULL,
  asn_id uuid NOT NULL REFERENCES asns(id) ON DELETE CASCADE,
  cidr cidr NOT NULL CHECK (family(cidr::inet)=4),
  country varchar(2) NOT NULL DEFAULT '',
  last_scan_at timestamptz,
  last_job_id text NOT NULL DEFAULT '',
  attempts integer NOT NULL DEFAULT 0,
  successes integer NOT NULL DEFAULT 0,
  PRIMARY KEY(config_hash,asn_id,cidr)
);
CREATE INDEX IF NOT EXISTS asn_region_scan_seed_targets_due_idx
  ON asn_region_scan_seed_targets(config_hash,last_scan_at);
-- Seed /24 neighbors in the same /16. They keep the search at 256-address
-- batches instead of expanding a whole /20, so a new cluster can be found
-- without paying the 4096-address blind-scan cost.
CREATE TABLE IF NOT EXISTS asn_region_scan_neighbor_targets (
  config_hash varchar(32) NOT NULL,
  asn_id uuid NOT NULL REFERENCES asns(id) ON DELETE CASCADE,
  cidr cidr NOT NULL CHECK (family(cidr::inet)=4),
  country varchar(2) NOT NULL DEFAULT '',
  source_cidr cidr NOT NULL,
  last_scan_at timestamptz,
  last_job_id text NOT NULL DEFAULT '',
  attempts integer NOT NULL DEFAULT 0,
  successes integer NOT NULL DEFAULT 0,
  PRIMARY KEY(config_hash,asn_id,cidr)
);
CREATE INDEX IF NOT EXISTS asn_region_scan_neighbor_targets_due_idx
  ON asn_region_scan_neighbor_targets(config_hash,last_scan_at);
CREATE TABLE IF NOT EXISTS ip_block_locations (
  block cidr PRIMARY KEY CHECK (family(block::inet)=4),
  locations jsonb NOT NULL DEFAULT '[]'::jsonb,
  checked_at timestamptz NOT NULL DEFAULT now()
);

-- Migrate node-bound ranges once. Keep the oldest ID so existing selections
-- remain valid where possible, merge notes, and retain any enabled copy.
DO $$
BEGIN
 IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='networks' AND column_name='node_id') THEN
  ALTER TABLE networks ALTER COLUMN description TYPE text;
  WITH merged AS (
   SELECT cidr,(array_agg(id ORDER BY created_at,id))[1] AS keep_id,
    bool_or(enabled) AS enabled,
    COALESCE(string_agg(DISTINCT NULLIF(description,''), E'\n'),'') AS description,
    COALESCE((array_agg(asn ORDER BY updated_at DESC,id) FILTER (WHERE asn<>''))[1],'') AS asn,
    COALESCE((array_agg(provider ORDER BY updated_at DESC,id) FILTER (WHERE provider<>''))[1],'') AS provider
   FROM networks GROUP BY cidr HAVING count(*)>1
  )
  UPDATE networks w SET enabled=m.enabled,description=m.description,asn=m.asn,provider=m.provider
  FROM merged m WHERE w.id=m.keep_id;
  DELETE FROM networks w USING (
   SELECT id,row_number() OVER(PARTITION BY cidr ORDER BY created_at,id) AS position FROM networks
  ) duplicates WHERE w.id=duplicates.id AND duplicates.position>1;
  ALTER TABLE networks DROP COLUMN node_id;
  ALTER TABLE networks DROP COLUMN action;
 END IF;
END $$;
CREATE UNIQUE INDEX IF NOT EXISTS networks_cidr_key ON networks(cidr);

CREATE TABLE IF NOT EXISTS protocol_networks (
 protocol varchar(32) NOT NULL,
 network_id uuid NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
 cidr cidr NOT NULL,
 checked_at timestamptz NOT NULL,
 PRIMARY KEY(protocol,network_id)
);
CREATE TABLE IF NOT EXISTS node_scan_schedules (
 protocol varchar(32) PRIMARY KEY,
 job_id text NOT NULL,
 job jsonb NOT NULL,
 enabled boolean NOT NULL DEFAULT true,
 updated_at timestamptz NOT NULL DEFAULT now()
);

-- Connectivity rounds are listed as records: one row per round, written when the
-- round starts and completed when it ends. Per-IP results are attached only for
-- the latest rounds, so the list stays cheap while a record can be reopened.
CREATE TABLE IF NOT EXISTS node_scan_rounds (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 job_id text NOT NULL,
 round integer NOT NULL,
 protocol varchar(32) NOT NULL,
 node_name varchar(80) NOT NULL DEFAULT '',
 scope varchar(16) NOT NULL DEFAULT 'full',
 url text NOT NULL DEFAULT '',
 cidrs text[] NOT NULL DEFAULT '{}',
 input jsonb NOT NULL DEFAULT '{}'::jsonb,
 started_at timestamptz NOT NULL,
 finished_at timestamptz,
 total integer NOT NULL DEFAULT 0,
 completed integer NOT NULL DEFAULT 0,
 success integer NOT NULL DEFAULT 0,
 status varchar(16) NOT NULL DEFAULT 'running',
 error text NOT NULL DEFAULT '',
 results jsonb NOT NULL DEFAULT '[]'::jsonb,
 updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (job_id, round)
);
CREATE INDEX IF NOT EXISTS node_scan_rounds_started_idx ON node_scan_rounds(started_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS node_scan_rounds_protocol_idx ON node_scan_rounds(protocol,started_at DESC);

-- Upgrade existing pools once: every address must have a result and none may
-- be available. The migration marker preserves subsequent manual restores.
CREATE TABLE IF NOT EXISTS app_migrations (
 name text PRIMARY KEY,
 applied_at timestamptz NOT NULL DEFAULT now()
);
WITH upgrade AS (
 INSERT INTO app_migrations(name) VALUES('backfill_empty_protocol_networks_v1')
 ON CONFLICT DO NOTHING RETURNING name
)
INSERT INTO protocol_networks(protocol,network_id,cidr,checked_at)
 SELECT s.protocol,w.id,w.cidr,max(s.checked_at)
 FROM networks w JOIN node_ip_pool s ON s.ip <<= w.cidr
 CROSS JOIN upgrade
 WHERE family(w.cidr)=4
 GROUP BY s.protocol,w.id,w.cidr
 HAVING NOT bool_or(s.available)
 AND count(*)=power(2::numeric,32-masklen(w.cidr))
 ON CONFLICT(protocol,network_id) DO NOTHING;

-- New ranges are queued atomically with their configuration. The per-pool
-- Redis lease serializes workers; unfinished work survives process restarts.
CREATE TABLE IF NOT EXISTS network_auto_scans (
 network_id uuid NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
 cidr cidr NOT NULL,
 protocol varchar(32) NOT NULL,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (network_id, protocol)
);

-- Full rechecks retain results and use one cutoff across overlapping ranges.
ALTER TABLE network_auto_scans ADD COLUMN IF NOT EXISTS recheck_after timestamptz;

-- Daily full patrols back off ranges that repeatedly produce no usable IPs.
CREATE TABLE IF NOT EXISTS network_scan_backoff (
 network_id uuid NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
 cidr cidr NOT NULL,
 protocol varchar(32) NOT NULL,
 no_output_streak integer NOT NULL DEFAULT 0 CHECK (no_output_streak >= 0),
 interval_days integer NOT NULL DEFAULT 1 CHECK (interval_days IN (1,3,5,7,15)),
 next_scan_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (network_id, protocol)
);

-- Keep previous agents and samples on ICMP; TCP histories are isolated by port.
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS mode text NOT NULL DEFAULT 'icmp' CHECK (mode IN ('icmp','tcp'));
ALTER TABLE latency_probes ADD COLUMN IF NOT EXISTS tcp_port integer NOT NULL DEFAULT 443 CHECK (tcp_port BETWEEN 1 AND 65535);
ALTER TABLE latency_probe_results ADD COLUMN IF NOT EXISTS mode text NOT NULL DEFAULT 'icmp' CHECK (mode IN ('icmp','tcp'));
ALTER TABLE latency_probe_results ADD COLUMN IF NOT EXISTS tcp_port integer NOT NULL DEFAULT 0 CHECK ((mode='icmp' AND tcp_port=0) OR (mode='tcp' AND tcp_port BETWEEN 1 AND 65535));
CREATE INDEX IF NOT EXISTS latency_probe_results_measurement_idx ON latency_probe_results(probe_id,ip,mode,tcp_port,checked_at DESC);
CREATE TABLE IF NOT EXISTS latency_probe_batches (
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 batch_id text NOT NULL CHECK (batch_id ~ '^[A-Z0-9]{26,32}$'),
 received_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (probe_id,batch_id)
);
CREATE INDEX IF NOT EXISTS latency_probe_batches_received_idx ON latency_probe_batches(received_at);

-- Match the deterministic order used by configuration and probe list pages.
CREATE INDEX IF NOT EXISTS nodes_page_idx ON nodes(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS networks_page_idx ON networks(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS latency_probes_page_idx ON latency_probes(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS cf_targets_page_idx ON cf_targets(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS cf_results_available_page_idx ON cf_results(target_id,ip) WHERE available;
CREATE INDEX IF NOT EXISTS cf_ip_pool_available_page_idx ON cf_ip_pool(ip) WHERE available;

-- Apply the requested 20-second interval once; later manual edits survive restart.
ALTER TABLE latency_probes ALTER COLUMN interval_seconds SET DEFAULT 20;
WITH upgrade AS (
 INSERT INTO app_migrations(name) VALUES('probe_interval_20_seconds_v1')
 ON CONFLICT DO NOTHING RETURNING name
)
UPDATE latency_probes SET interval_seconds=20 WHERE EXISTS(SELECT 1 FROM upgrade);


-- gRPC is the sole connectivity sample; old rounds remain as history.
DO $$
BEGIN
 IF NOT EXISTS(SELECT 1 FROM app_migrations WHERE name='shared_grpc_connectivity_v1') THEN
  INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
  SELECT DISTINCT ON (ip) 'grpc',ip,available,delay_ms,checked_at,config_hash,certificate
  FROM node_ip_pool p WHERE protocol IN ('vless/grpc','trojan/grpc')
  AND EXISTS(SELECT 1 FROM nodes n WHERE n.enabled AND md5(n.share_uri)=p.config_hash)
  ORDER BY ip,checked_at DESC,protocol
  ON CONFLICT(protocol,ip) DO UPDATE SET available=excluded.available,delay_ms=excluded.delay_ms,
   checked_at=excluded.checked_at,config_hash=excluded.config_hash,certificate=excluded.certificate
  WHERE node_ip_pool.checked_at<excluded.checked_at;

  INSERT INTO protocol_networks(protocol,network_id,cidr,checked_at)
  SELECT DISTINCT ON (network_id) 'grpc',network_id,cidr,checked_at FROM protocol_networks
  WHERE protocol IN ('vless/grpc','trojan/grpc') ORDER BY network_id,checked_at DESC
  ON CONFLICT DO NOTHING;
  DELETE FROM protocol_networks WHERE protocol<>'grpc';
  DELETE FROM protocol_networks w WHERE w.protocol='grpc' AND EXISTS(
   SELECT 1 FROM node_ip_evidence p WHERE p.protocol='grpc' AND p.available
   AND p.ip <<= w.cidr AND p.checked_at>=w.checked_at);

  INSERT INTO node_scan_schedules(protocol,job_id,job,enabled,updated_at)
  SELECT 'grpc',job_id,jsonb_set(job,'{protocol}','"grpc"'::jsonb),enabled,updated_at
  FROM node_scan_schedules WHERE enabled AND protocol IN ('vless/grpc','trojan/grpc')
  ORDER BY updated_at DESC,protocol LIMIT 1 ON CONFLICT DO NOTHING;
  UPDATE node_scan_schedules SET enabled=false WHERE protocol<>'grpc';

  INSERT INTO network_auto_scans(network_id,cidr,protocol,user_id,created_at,recheck_after)
  SELECT DISTINCT ON (network_id) network_id,cidr,'grpc',user_id,created_at,recheck_after
  FROM network_auto_scans WHERE protocol<>'cf'
  ORDER BY network_id,recheck_after ASC NULLS LAST,created_at
  ON CONFLICT DO NOTHING;
  DELETE FROM network_auto_scans WHERE protocol NOT IN ('grpc','cf');
  INSERT INTO app_migrations(name) VALUES('shared_grpc_connectivity_v1');
 END IF;
END $$;

-- Project shared evidence onto each configured protocol for lists and DNS.
-- The original configuration and certificate checks still govern admission.
CREATE OR REPLACE VIEW shared_node_ip_pool AS
 SELECT protocols.protocol,p.ip,p.available,p.delay_ms,p.checked_at,p.config_hash,p.certificate
 FROM current_node_ip_pool p CROSS JOIN (
  SELECT DISTINCT split_part(share_uri, '://', 1)||'/'||
   COALESCE(substring(share_uri FROM '[?&]type=([^&#]+)'), 'tcp') AS protocol
  FROM nodes WHERE enabled AND share_uri ~ '^(vless|trojan)://'
 ) protocols WHERE p.protocol='grpc';

CREATE OR REPLACE VIEW available_node_ip_pool AS
 -- Compute the enabled configurations and protocols once per statement, not per IP.
 WITH configs AS MATERIALIZED (
  SELECT md5(share_uri) AS config_hash FROM nodes WHERE enabled AND share_uri<>''
 ), protocols AS MATERIALIZED (
  SELECT DISTINCT split_part(share_uri, '://', 1)||'/'||
   COALESCE(substring(share_uri FROM '[?&]type=([^&#]+)'), 'tcp') AS protocol
  FROM nodes WHERE enabled AND share_uri ~ '^(vless|trojan)://'
 )
 SELECT p.ip,protocols.protocol,p.delay_ms,p.checked_at
 FROM node_ip_pool p CROSS JOIN protocols WHERE p.protocol='grpc' AND p.available AND family(p.ip)=4
 AND p.certificate->>'status' IN ('passed','not_required')
 AND p.config_hash IN (SELECT config_hash FROM configs)
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip);

-- Detailed measurements serve live decisions; older measurements are compacted.
CREATE TABLE IF NOT EXISTS latency_probe_rollups (
 probe_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 ip inet NOT NULL,
 mode text NOT NULL CHECK (mode IN ('icmp','tcp')),
 tcp_port integer NOT NULL CHECK ((mode='icmp' AND tcp_port=0) OR (mode='tcp' AND tcp_port BETWEEN 1 AND 65535)),
 bucket_start timestamptz NOT NULL,
 sample_count bigint NOT NULL CHECK (sample_count>0),
 success_count bigint NOT NULL CHECK (success_count BETWEEN 0 AND sample_count),
 delay_sum double precision NOT NULL,
 min_delay_ms double precision,
 max_delay_ms double precision,
 UNIQUE(probe_id,ip,mode,tcp_port,bucket_start)
);
ALTER TABLE latency_probe_rollups DROP COLUMN IF EXISTS id;
-- Leave room for HOT updates when a bucket is merged across batches.
ALTER TABLE latency_probe_rollups SET (fillfactor=90);
CREATE INDEX IF NOT EXISTS latency_probe_rollups_time_idx ON latency_probe_rollups(bucket_start);
-- Match compactProbeSamples so an empty legacy-bucket check skips aligned rows.
CREATE INDEX IF NOT EXISTS latency_probe_rollups_rebin_idx ON latency_probe_rollups(bucket_start)
 WHERE bucket_start<>date_bin('15 minutes',bucket_start,'2000-01-01'::timestamptz);

CREATE TABLE IF NOT EXISTS engine_jobs (
    job_id text PRIMARY KEY,
    kind text NOT NULL,
    status text NOT NULL DEFAULT 'pending',
    created_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    finished_at timestamptz,
    error text
);
CREATE INDEX IF NOT EXISTS engine_jobs_pending_idx ON engine_jobs(status, created_at);

-- Legacy per-node copies and append-only health journals had no readers.
-- Keep the shared pool/recovery projections and reclaim their storage.
DROP TABLE IF EXISTS ip_results;
DROP TABLE IF EXISTS ip_health_checks;
-- The measurement index already covers probe_id,ip; the older index only
-- duplicated write amplification on the highest-volume table.
DROP INDEX IF EXISTS latency_probe_results_probe_ip_time_idx;
-- DNS history only needs the summary fields. The newest sync snapshot keeps its
-- applied records because available-IP DNS status matches them; per-IP
-- candidates are never read from history. Current settings keep full plan lists
-- for the records/candidates tabs.
UPDATE dns_sync_runs SET report=report-'records'-'candidates'
WHERE report ?| ARRAY['records','candidates']
AND id<>COALESCE((SELECT id FROM dns_sync_runs WHERE report->>'mode'='sync' AND jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0 ORDER BY id DESC LIMIT 1),-1);
UPDATE dns_sync_runs SET report=report-'candidates'
WHERE report ? 'candidates'
AND id=COALESCE((SELECT id FROM dns_sync_runs WHERE report->>'mode'='sync' AND jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0 ORDER BY id DESC LIMIT 1),-1);

-- The available-IP list is polled every 10 s. Its candidate set used to be
-- rebuilt from the whole connectivity table on every request (three times per
-- request: DNS pre-filter, count/facets and the page), which cost hundreds of
-- milliseconds per call once node_ip_pool held millions of scan results.
-- This projection is refreshed by the worker and read directly by the list
-- endpoints; it keeps the admission rules of available_node_ip_pool and adds
-- the metadata the list filters and sorts on.
CREATE OR REPLACE VIEW available_ip_snapshot_source AS
 WITH protocols AS MATERIALIZED (
  SELECT DISTINCT split_part(share_uri,'://',1)||'/'||
   COALESCE(substring(share_uri FROM '[?&]type=([^&#]+)'),'tcp') AS protocol
  FROM nodes WHERE enabled AND share_uri ~ '^(vless|trojan)://'
 ), checks AS MATERIALIZED (
  SELECT p.ip,pr.protocol,p.delay_ms,p.checked_at
  FROM node_ip_pool p CROSS JOIN protocols pr
  WHERE p.protocol='grpc' AND p.available AND family(p.ip)=4
   AND p.certificate->>'status' IN ('passed','not_required')
   AND EXISTS(SELECT 1 FROM nodes n WHERE n.enabled AND n.share_uri<>'' AND md5(n.share_uri)=p.config_hash)
   AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)
 ), candidates AS MATERIALIZED (
  SELECT ip,
   array_agg(DISTINCT protocol ORDER BY protocol) AS protocols,
   jsonb_agg(jsonb_build_object(
    'protocol',protocol,'delay_ms',delay_ms,'node_id','','node_name','协议共用 IP 池',
    'checked_at',checked_at) ORDER BY protocol) AS checks,
   max(checked_at) AS last_checked_at
  FROM checks GROUP BY ip
 ), asn_match AS MATERIALIZED (
  -- 手工维护的 networks 只覆盖少数网段（生产 189 段仅覆盖约 20% 的 IP），
  -- 其余 IP 用 ASN 前缀库补齐，否则列表里大片 IP 的 ASN/服务商是空的。
  -- 前缀匹配走 asn_prefixes_prefix_gist_idx，每个 IP 只保留最长前缀。
  SELECT c.ip,('AS'||a.asn_number) AS asn,
   COALESCE(NULLIF(a.holder,''),a.name,'') AS provider,
   masklen(p.prefix) AS prefix_len
  FROM candidates c
  JOIN asn_prefixes p ON p.prefix >>= c.ip
  JOIN asns a ON a.id=p.asn_id
 ), asn_best AS MATERIALIZED (
  SELECT DISTINCT ON (ip) ip,asn,provider FROM asn_match ORDER BY ip,prefix_len DESC
 )
 SELECT c.ip,
  COALESCE(NULLIF(info.asn,''),asninfo.asn,'')::text AS asn,
  COALESCE(NULLIF(info.provider,''),asninfo.provider,'')::text AS provider,
  COALESCE(o.country,l.country,'')::text AS country,
  c.protocols,c.checks,c.last_checked_at
 FROM candidates c
 LEFT JOIN LATERAL (
  SELECT w.asn,w.provider FROM networks w
  WHERE w.enabled AND c.ip <<= w.cidr AND (w.asn<>'' OR w.provider<>'')
  ORDER BY masklen(w.cidr) DESC,w.updated_at DESC,w.id LIMIT 1
 ) info ON true
 LEFT JOIN asn_best asninfo ON asninfo.ip=c.ip
 LEFT JOIN dns_ip_locations l ON l.ip=c.ip AND l.policy_version=3
 LEFT JOIN ip_location_overrides o ON o.ip=c.ip;

CREATE TABLE IF NOT EXISTS available_ip_snapshot (
 ip inet PRIMARY KEY,
 asn text NOT NULL DEFAULT '',
 provider text NOT NULL DEFAULT '',
 country text NOT NULL DEFAULT '',
 protocols text[] NOT NULL DEFAULT '{}',
 checks jsonb NOT NULL DEFAULT '[]'::jsonb,
 last_checked_at timestamptz,
 refreshed_at timestamptz NOT NULL DEFAULT now()
);

-- Seed the projection during the migration so the first request after the
-- restart already has data; the worker keeps it current afterwards.
INSERT INTO available_ip_snapshot(ip,asn,provider,country,protocols,checks,last_checked_at)
SELECT ip,asn,provider,country,protocols,checks,last_checked_at FROM available_ip_snapshot_source
ON CONFLICT(ip) DO NOTHING;

-- Cached totals for lists whose count is expensive to recompute per request.
CREATE TABLE IF NOT EXISTS list_counters (
 name text PRIMARY KEY,
 value bigint NOT NULL DEFAULT 0,
 updated_at timestamptz NOT NULL DEFAULT now()
);

-- Only admitted addresses need durable state. Raw ICMP samples expire independently.
CREATE TABLE IF NOT EXISTS latency_probe_t1_members (
 ip inet NOT NULL,
 unicom_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 telecom_id uuid NOT NULL REFERENCES latency_probes(id) ON DELETE CASCADE,
 PRIMARY KEY (ip,unicom_id,telecom_id),
 CHECK (unicom_id<>telecom_id)
);

CREATE OR REPLACE FUNCTION ping_tier_samples(unicom text, telecom text, targets inet[], us_rules jsonb)
RETURNS TABLE(ip inet, unicom_ok boolean, telecom_ok boolean, unicom_green boolean, telecom_green boolean)
LANGUAGE sql STABLE AS $$
 WITH online AS MATERIALIZED (
   SELECT p.id,p.id::text=unicom AS is_unicom,
     make_interval(secs=>2*(interval_seconds+30+
       ceil(greatest(coalesce((SELECT value FROM list_counters WHERE name='probe_targets'),0),1)::numeric/concurrency)::int
       *(ceil(timeout_ms::numeric/1000)::int+2))) AS max_age
   FROM latency_probes p WHERE p.id::text IN (unicom,telecom) AND unicom<>telecom
     AND mode='icmp' AND enabled AND last_seen>now()-make_interval(secs=>
       CASE WHEN heartbeat_at IS NOT NULL THEN 90 ELSE greatest(90,interval_seconds*3) END)
 ), paired AS (
   SELECT t.ip,bool_or(l.success) FILTER (WHERE p.is_unicom) AS unicom_ok,
     bool_or(l.success) FILTER (WHERE NOT p.is_unicom) AS telecom_ok,
     max(l.delay_ms) FILTER (WHERE p.is_unicom AND l.success) AS unicom_ms,
     max(l.delay_ms) FILTER (WHERE NOT p.is_unicom AND l.success) AS telecom_ms
   FROM (SELECT DISTINCT unnest(targets) AS ip) t LEFT JOIN online p ON true
   LEFT JOIN LATERAL (
     SELECT r.success,r.delay_ms FROM latency_probe_results r
     WHERE r.probe_id=p.id AND r.ip=t.ip AND r.mode='icmp' AND r.tcp_port=0
       AND r.checked_at>now()-p.max_age AND r.checked_at<=now()+interval '2 minutes'
     ORDER BY r.checked_at DESC,r.id DESC LIMIT 1
   ) l ON true GROUP BY t.ip
 ), located AS (
   SELECT a.*,upper(trim(coalesce(o.country,nullif(g.country,''),s.country,''))) AS country,
     lower(coalesce(o.region,g.location->>'region','')) AS region,
     lower(coalesce(o.city,g.location->>'city','')) AS city
   FROM paired a LEFT JOIN ip_location_overrides o ON o.ip=a.ip
   LEFT JOIN dns_ip_locations g ON g.ip=a.ip LEFT JOIN available_ip_snapshot s ON s.ip=a.ip
 ), limits AS (
   SELECT l.*, CASE
     WHEN country IN ('HK','MO') THEN 50 WHEN country='TW' THEN 60
     WHEN country IN ('JP','KR') THEN 70 WHEN country='SG' THEN 80
     WHEN country IN ('MY','TH','VN','PH','ID','KH','LA','MM','BN','TL') THEN 100
     WHEN country='US' THEN coalesce((SELECT (rule->>'green')::int
       FROM jsonb_array_elements(us_rules) WITH ORDINALITY rules(rule,position)
       WHERE (region||' '||city) ~ replace(rule->>'place',$re$\b$re$,$re$\y$re$)
         OR trim(region) ~ (rule->>'region') ORDER BY position LIMIT 1),160)
     ELSE 200 END AS green
   FROM located l
 )
 SELECT l.ip,l.unicom_ok,l.telecom_ok,coalesce(l.unicom_ms<=green,false),coalesce(l.telecom_ms<=green,false)
 FROM limits l
$$;

CREATE OR REPLACE FUNCTION refresh_ping_t1(unicom text, telecom text, targets inet[], us_rules jsonb)
RETURNS void LANGUAGE plpgsql VOLATILE AS $$
DECLARE
 u uuid;
 d uuid;
BEGIN
 IF unicom='' OR telecom='' OR unicom=telecom OR cardinality(targets)=0 THEN RETURN; END IF;
 SELECT id INTO u FROM latency_probes WHERE id::text=unicom AND mode='icmp';
 SELECT id INTO d FROM latency_probes WHERE id::text=telecom AND mode='icmp';
 IF u IS NULL OR d IS NULL THEN RETURN; END IF;
 -- Serialize the two reporters. The following statement sees the preceding commit
 -- under READ COMMITTED and always selects by measurement time, including replays.
 PERFORM pg_advisory_xact_lock(hashtext('ping_t1_members'),hashtext(unicom||telecom));
 IF targets IS NULL THEN
   -- Seed existing addresses when migrating a configured installation.
   SELECT ARRAY(SELECT DISTINCT r.ip FROM latency_probe_results r
     WHERE r.probe_id IN (u,d) AND r.mode='icmp' AND r.tcp_port=0
       AND r.checked_at>now()-interval '24 hours') INTO targets;
 END IF;
 WITH samples AS MATERIALIZED (SELECT * FROM ping_tier_samples(unicom,telecom,targets,us_rules)),
 removed AS (
   DELETE FROM latency_probe_t1_members m USING samples s
   WHERE m.ip=s.ip AND m.unicom_id=u AND m.telecom_id=d AND NOT s.unicom_ok AND NOT s.telecom_ok
 )
 INSERT INTO latency_probe_t1_members(ip,unicom_id,telecom_id)
 SELECT ip,u,d FROM samples WHERE unicom_green AND telecom_green
 ON CONFLICT DO NOTHING;
END
$$;

INSERT INTO list_counters(name,value,updated_at)
SELECT 'certificate_issues',count(*),now() FROM node_ip_pool WHERE certificate->>'status'='invalid'
ON CONFLICT(name) DO NOTHING;


