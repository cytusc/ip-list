package ipguard

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (a *app) registerPreferredIPs(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	mux.Handle("GET /available-ips/preferred", protect(http.HandlerFunc(a.preferredIPs)))
	mux.Handle("GET /home-selector/candidates", protect(http.HandlerFunc(a.homeSelectorCandidates)))
	mux.Handle("GET /home-selector/speed", protect(http.HandlerFunc(a.homeSelectorSpeed)))
	mux.HandleFunc("POST /probe-agent/urltest/claim", a.claimURLTest)
	mux.HandleFunc("POST /probe-agent/urltest/results", a.reportURLTest)
	mux.HandleFunc("POST /probe-agent/urltest/compare/claim", a.claimPreferredDownload)
	mux.HandleFunc("POST /probe-agent/urltest/compare/results", a.reportPreferredDownload)
}

type preferredConfig struct {
	nodes                      map[string]string
	telecom, unicom            string
	protocol, table, templates string
}

func loadPreferredConfig(w http.ResponseWriter, r *http.Request) (preferredConfig, bool) {
	cfg := preferredConfig{protocol: "vless", table: "urltest_results", templates: preferredNodesSQL}
	query := r.URL.Query()
	if query.Has("protocol") {
		cfg.protocol = query.Get("protocol")
		if len(query["protocol"]) != 1 || (cfg.protocol != "vless" && cfg.protocol != "vmess") {
			apiError(w, 422, "无效的优选协议", nil)
			return preferredConfig{}, false
		}
	}
	key := "URLTEST_NODES"
	if cfg.protocol == "vmess" {
		key = "URLTEST_VMESS_NODES"
		cfg.table = "vmess_urltest_results"
		cfg.templates = `SELECT key AS country,value AS share_uri,encode(sha256(convert_to(value,'UTF8')),'hex') AS node_hash FROM jsonb_each_text($1::jsonb)`
	}
	cfg.unicom, cfg.telecom = pingTierProbeIDs()
	if json.Unmarshal([]byte(os.Getenv(key)), &cfg.nodes) != nil || cfg.nodes["HK"] == "" ||
		validate.Var(cfg.telecom, "uuid") != nil ||
		(cfg.unicom != "" && (cfg.unicom == cfg.telecom || validate.Var(cfg.unicom, "uuid") != nil)) {
		return cfg, false
	}
	for code, name := range cfg.nodes {
		if cfg.protocol == "vmess" {
			if !strings.HasPrefix(name, "vmess://") {
				return cfg, false
			}
			if _, err := NewURLTestProbe(name, ""); err != nil {
				return cfg, false
			}
		}
		if code == "" || strings.ToUpper(dnsCountry(code)) != code || strings.TrimSpace(name) == "" {
			return cfg, false
		}
	}
	return cfg, true
}

type URLTestTarget struct {
	SpeedOnly bool   `json:"speed_only,omitempty"`
	Quality   bool   `json:"quality,omitempty"`
	IP        string `json:"ip"`
	Node      string `json:"node"`
}

type URLTestTask struct {
	Batch     string          `json:"batch"`
	Interface string          `json:"interface_name"`
	Targets   []URLTestTarget `json:"targets"`
}

type URLTestSample struct {
	IP      string               `json:"ip"`
	Ping    float64              `json:"ping_ms"`
	Delay   int                  `json:"urltest_ms"`
	Quality *QualityMeasurements `json:"quality,omitempty"`
}

type URLTestReport struct {
	Batch   string          `json:"batch"`
	Samples []URLTestSample `json:"samples"`
}

func (a *app) urlTestProbe(w http.ResponseWriter, r *http.Request) (preferredConfig, string) {
	id, ok := a.authorizeLatencyProbe(r)
	if !ok {
		apiError(w, 401, "探针密钥无效或已停用", nil)
		return preferredConfig{}, ""
	}
	cfg, enabled := loadPreferredConfig(w, r)
	if cfg.protocol == "" {
		return cfg, ""
	}
	if !enabled || (id != cfg.telecom && (cfg.unicom == "" || id != cfg.unicom)) {
		if strings.HasSuffix(r.URL.Path, "/claim") {
			respond(w, 200, URLTestTask{})
		} else {
			apiError(w, 403, "该探针未启用优选测速", nil)
		}
		return cfg, ""
	}
	return cfg, id
}

const preferredNodesSQL = `SELECT DISTINCT ON (c.key) c.key AS country,n.share_uri,n.config_hash AS node_hash
 FROM jsonb_each_text($1::jsonb) c JOIN node_proxy_samples n
 ON substring(n.share_uri FROM '[?&]sni=([^&#]+)')=c.value
 WHERE n.share_uri LIKE 'vless://%' AND substring(n.share_uri FROM '[?&]type=([^&#]+)')='grpc'
 ORDER BY c.key,n.config_hash`

const qualityFreshFor = "interval '24 hours'"
const qualityScoreSQL = "q.urltest_p95_ms+q.gap_p95_ms+q.ping_p95_ms/4+100*(5-q.paired)"

// An older worker may update measured_at, but cannot give that new sample 204 evidence.
const qualityVerifiedSQL = "(q.http_204_at IS NOT DISTINCT FROM q.measured_at)"

func qualityEntry(r *http.Request) string {
	if r.URL.Query().Get("quality") != "entry" {
		return ""
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(os.Getenv("URLTEST_QUALITY_ENTRY")))
	if err != nil || !validQualityEntry(ip) {
		return ""
	}
	return ip.String()
}

// Only one download lease across both protocols and probes.
func (a *app) claimSpeed(r *http.Request, cfg preferredConfig, id, entry string) (URLTestTask, error) {
	if id == cfg.unicom && cfg.unicom != "" && os.Getenv("HOME_SELECTOR_REFERENCE_PROBE_ID") != "" {
		return URLTestTask{}, nil
	}
	ctx := r.Context()
	var task URLTestTask
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return task, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(736429103)"); err != nil {
		return task, err
	}
	target := URLTestTarget{Quality: true, SpeedOnly: true}
	err = tx.QueryRow(ctx, `WITH templates AS (`+cfg.templates+`), candidate AS (
 SELECT u.ip,p.interface_name,n.share_uri FROM `+cfg.table+` u,templates n,latency_probes p,route_quality q,available_ip_snapshot s
 WHERE p.id=$2 AND p.enabled AND u.probe_id=p.id AND ($3='' OR u.ip=NULLIF($3,'')::inet) AND s.ip=u.ip AND s.country=u.country
 AND (u.country,u.node_hash)=(n.country,n.node_hash)
 AND (q.probe_id,q.protocol,q.ip,q.node_hash)=(p.id,$4,u.ip,u.node_hash)
 AND `+qualityVerifiedSQL+` AND q.measured_at>now()-`+qualityFreshFor+`
 AND NOT EXISTS(SELECT FROM preferred_download_trials WHERE
   completed_at IS NULL AND leased_at>now()-interval '3 minutes'
   OR stopped_for_limit AND leased_at>now()-interval '30 minutes')
 AND q.downloads=0 AND NOT q.recheck_requested AND NOT coalesce(u.last_quality_attempt ?| array['speed_only','attempts'],false)
 AND NOT EXISTS(SELECT FROM ip_blacklist WHERE ip=u.ip)
 AND (u.batch IS NULL OR u.assigned_at<now()-interval '3 minutes')
 AND NOT EXISTS(SELECT FROM urltest_results WHERE last_quality_attempt ? 'speed_only' AND batch IS NOT NULL AND assigned_at>now()-interval '3 minutes')
 AND NOT EXISTS(SELECT FROM vmess_urltest_results WHERE last_quality_attempt ? 'speed_only' AND batch IS NOT NULL AND assigned_at>now()-interval '3 minutes')
 ORDER BY q.measured_at,u.ip LIMIT 1 FOR UPDATE OF u SKIP LOCKED)
 UPDATE `+cfg.table+` u SET batch=gen_random_uuid(),assigned_at=now(),
 last_quality_attempt=coalesce(u.last_quality_attempt,'{}') || '{"speed_only":true}'::jsonb
 FROM candidate c WHERE u.probe_id=$2 AND u.ip=c.ip
 RETURNING u.batch::text,c.interface_name,c.share_uri,host(u.ip)`, cfg.nodes, id, entry, cfg.protocol).Scan(&task.Batch, &task.Interface, &target.Node, &target.IP)
	if errors.Is(err, pgx.ErrNoRows) {
		return task, nil
	}
	if err != nil {
		return task, err
	}
	task.Targets = []URLTestTarget{target}
	return task, tx.Commit(ctx)
}

func (a *app) claimURLTest(w http.ResponseWriter, r *http.Request) {
	cfg, id := a.urlTestProbe(w, r)
	if id == "" {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if cloudSpeedProbe(id) {
		respond(w, 200, URLTestTask{})
		return
	}
	entry := qualityEntry(r)
	pool := r.URL.Query().Get("quality") == "pool"
	speed := r.URL.Query().Get("speed")
	if speed == "only" && entry == "" && !pool {
		respond(w, 200, URLTestTask{})
		return
	}
	limit := 16
	if pool || entry != "" {
		limit = 4
		if speed == "1" || speed == "only" {
			task, err := a.claimSpeed(r, cfg, id, entry)
			if err != nil {
				dbError(w, err)
				return
			}
			if len(task.Targets) > 0 || speed == "only" {
				respond(w, 200, task)
				return
			}
		}
	}
	priority := []string{}
	if pool {
		if published := readPublishedNodes(a.publishedNodesPath, cfg.protocol); published != nil {
			line := "telecom"
			if cfg.unicom != "" && id == cfg.unicom {
				line = "unicom"
			}
			for _, group := range published.Nodes {
				if ip := group[line]; ip != "" {
					priority = append(priority, ip)
				}
			}
		}
	}
	rows, err := a.db.Query(r.Context(), `
 WITH templates AS MATERIALIZED (`+cfg.templates+`), job AS (
 SELECT gen_random_uuid() AS batch,interface_name FROM latency_probes WHERE id=$2 AND enabled
 ), renewal_shortlist AS MATERIALIZED (
 SELECT ip FROM (
  SELECT s.ip,row_number() OVER(PARTITION BY s.country ORDER BY `+qualityVerifiedSQL+` DESC,CASE WHEN $8 THEN q.paired ELSE 0 END DESC,
     CASE WHEN $8 THEN `+qualityScoreV2SQL+` ELSE `+qualityScoreSQL+` END,s.ip) AS rank
  FROM available_ip_snapshot s JOIN templates n ON n.country=s.country
  JOIN route_quality q ON q.probe_id=$2 AND q.protocol=$3 AND q.ip=s.ip AND q.node_hash=n.node_hash
  LEFT JOIN ip_location_overrides o ON o.ip=s.ip
  LEFT JOIN dns_ip_locations l ON l.ip=s.ip AND l.policy_version=3
  WHERE $6 AND s.country=COALESCE(o.country,l.country,s.country)
    AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 ) ranked WHERE rank<=3 ORDER BY rank,ip LIMIT 15
 ), candidates AS (
 SELECT s.ip,s.country,n.node_hash,u.xmin AS version FROM available_ip_snapshot s JOIN templates n ON n.country=s.country
 LEFT JOIN `+cfg.table+` u ON u.probe_id=$2 AND u.ip=s.ip
 WHERE family(s.ip)=4 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 AND (NOT $6 OR (masklen(s.ip)=32 AND NOT (s.ip <<= ANY(ARRAY['0.0.0.0/8','10.0.0.0/8','127.0.0.0/8','169.254.0.0/16',
 '172.16.0.0/12','192.168.0.0/16','224.0.0.0/3']::inet[]))))
 AND NOT EXISTS(SELECT 1 FROM route_quality q WHERE q.probe_id=$2 AND q.protocol=$3 AND q.ip=s.ip AND q.node_hash=n.node_hash
 AND NOT (
     (($6 OR s.ip IS NOT DISTINCT FROM NULLIF($5,'')::inet) AND q.recheck_requested)
     OR ((s.ip IS NOT DISTINCT FROM NULLIF($5,'')::inet
          OR ($6 AND (s.ip=ANY($7::text[]::inet[]) OR s.ip IN (SELECT ip FROM renewal_shortlist))))
         AND (NOT `+qualityVerifiedSQL+` OR q.measured_at<=now()-`+qualityFreshFor+`
               OR ($8 AND (q.measured_at<=now()-interval '2 hours'
                 OR u.last_quality_attempt @> '{"proxy_failures":1}'
                 AND (u.last_quality_attempt->>'proxy_failed_at')::timestamptz
                   > greatest(q.measured_at,now()-interval '2 hours')))))
 ))
 AND (u.assigned_at IS NULL OR (u.country,u.node_hash) IS DISTINCT FROM (s.country,n.node_hash)
      OR ((u.batch IS NULL OR u.assigned_at < now()-interval '3 minutes') AND CASE
          WHEN u.measured_at IS NULL OR u.last_quality_attempt ? 'paired' THEN u.batch IS NOT NULL OR u.assigned_at < now()-CASE
              WHEN $8 AND u.last_quality_attempt @> '{"proxy_failures":1,"http_204_verified":true}'
                    AND (s.ip=ANY($7::text[]::inet[]) OR s.ip IN (SELECT ip FROM renewal_shortlist))
                    THEN interval '30 minutes'
               WHEN u.last_quality_attempt @> '{"paired":0,"failures":{"probe":0}}' THEN interval '6 hours'
              ELSE interval '30 minutes' END
          WHEN $6 OR s.ip=NULLIF($5,'')::inet THEN true
          ELSE u.measured_at < now()-CASE WHEN u.ping_ms>0 AND u.urltest_ms>0 THEN interval '20 hours' ELSE interval '6 hours' END
      END))
 ORDER BY (s.ip=NULLIF($5,'')::inet) IS TRUE DESC, (s.ip=ANY($7::text[]::inet[])) DESC,
          u.assigned_at NULLS FIRST,s.ip LIMIT $4
 ), claimed AS (
 INSERT INTO `+cfg.table+` AS old(probe_id,ip,country,node_hash,batch,assigned_at)
 SELECT $2,c.ip,c.country,c.node_hash,j.batch,now() FROM candidates c CROSS JOIN job j
 ON CONFLICT(probe_id,ip) DO UPDATE SET country=excluded.country,node_hash=excluded.node_hash,
 batch=excluded.batch,assigned_at=now(),
 last_quality_attempt=CASE WHEN (old.country,old.node_hash)=(excluded.country,excluded.node_hash) THEN old.last_quality_attempt - 'speed_only' END,
 measured_at=CASE WHEN (old.country,old.node_hash)=(excluded.country,excluded.node_hash) THEN old.measured_at END
 WHERE old.xmin=(SELECT version FROM candidates WHERE ip=excluded.ip)
 RETURNING ip,country,batch
 )
 SELECT j.batch::text,j.interface_name,host(c.ip),n.share_uri FROM claimed c
 JOIN job j ON j.batch=c.batch JOIN templates n ON n.country=c.country
 ORDER BY (c.ip=ANY($7::text[]::inet[])) DESC, c.ip`, cfg.nodes, id, cfg.protocol, limit, entry, pool, priority, preferredPolicyV2Enabled())
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	var task URLTestTask
	for rows.Next() {
		var target URLTestTarget
		if err := rows.Scan(&task.Batch, &task.Interface, &target.IP, &target.Node); err != nil {
			dbError(w, err)
			return
		}
		target.Quality = pool || target.IP == entry
		task.Targets = append(task.Targets, target)
	}
	if err := rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, task)
}

func (a *app) reportURLTest(w http.ResponseWriter, r *http.Request) {
	cfg, id := a.urlTestProbe(w, r)
	if id == "" {
		return
	}
	var report URLTestReport
	if !decode(w, r, &report) {
		return
	}
	if validate.Var(report.Batch, "uuid") != nil || len(report.Samples) == 0 || len(report.Samples) > 16 {
		apiError(w, 422, "无效的测速批次", nil)
		return
	}
	seen := make(map[string]bool)
	type measurement struct {
		URLTestSample
		qualitySummary
		SpeedOnly bool              `json:"speed_only"`
		HTTP204   bool              `json:"http_204_verified"`
		Attempts  []downloadAttempt `json:"attempts,omitempty"`
		Hash      string            `json:"node_hash,omitempty"`
		Failures  *QualityFailures  `json:"failures,omitempty"`
	}
	values := make([]measurement, len(report.Samples))
	entry := qualityEntry(r)
	pool := r.URL.Query().Get("quality") == "pool"
	speed := r.URL.Query().Get("speed")
	for index, sample := range report.Samples {
		ip, ok := canonicalIP(sample.IP)
		if !ok || ip != sample.IP || seen[ip] || sample.Ping < 0 || sample.Ping > 60000 ||
			sample.Delay < 0 || sample.Delay > 60000 || (sample.Ping == 0) != (sample.Delay == 0) {
			apiError(w, 422, "无效的配对结果", nil)
			return
		}
		seen[ip] = true
		values[index].URLTestSample = sample
		if pool && (sample.Quality == nil || sample.Quality.SpeedOnly != (speed == "only")) {
			apiError(w, 422, "质量任务类型不匹配", nil)
			return
		}
		if sample.Quality == nil {
			continue
		}
		summary, valid := sample.Quality.summarize()
		if !valid || sample.Ping != 0 || (sample.Quality.SpeedOnly && (len(report.Samples) != 1 || (speed != "1" && speed != "only"))) {
			apiError(w, 422, "无效的质量样本", nil)
			return
		}
		addr, _ := netip.ParseAddr(ip)
		if !validQualityEntry(addr) || (!pool && ip != entry) {
			apiError(w, 409, "入口未获准建档", nil)
			return
		}
		err := a.db.QueryRow(r.Context(), `WITH templates AS (`+cfg.templates+`)
 SELECT COALESCE((SELECT n.node_hash FROM templates n JOIN `+cfg.table+` u USING(country,node_hash)
 WHERE u.probe_id=$2 AND u.batch=$3 AND u.ip=$4),'')`, cfg.nodes, id, report.Batch, ip).Scan(&values[index].Hash)
		if err != nil {
			dbError(w, err)
			return
		}
		if values[index].Hash == "" {
			apiError(w, 409, "入口任务已过期或模板已变更", nil)
			return
		}
		values[index].qualitySummary = summary
		values[index].SpeedOnly = sample.Quality.SpeedOnly
		values[index].HTTP204 = sample.Quality.HTTP204
		values[index].Attempts = sample.Quality.Attempts
		values[index].Failures = sample.Quality.Failures
		values[index].Quality = nil
	}
	result, err := a.db.Exec(r.Context(), `
 WITH samples AS (SELECT * FROM jsonb_to_recordset($3::jsonb) AS x(ip inet,ping_ms float8,urltest_ms int,node_hash text,failures jsonb,speed_only bool,attempts jsonb,http_204_verified bool,
 paired int,ping_p50_ms float8,ping_p95_ms float8,urltest_p50_ms float8,urltest_p95_ms float8,gap_p50_ms float8,gap_p95_ms float8,downloads int,speed_mib_s float8)),
 matched AS (SELECT x.*,u.last_quality_attempt AS prior_quality FROM `+cfg.table+` u JOIN samples x ON u.ip=x.ip
 WHERE u.probe_id=$1 AND u.batch=$2 AND (x.node_hash IS NULL OR x.node_hash=u.node_hash)
 AND x.speed_only=coalesce(u.last_quality_attempt ? 'speed_only',false)
 AND (x.node_hash IS NULL OR (EXISTS(SELECT FROM available_ip_snapshot s WHERE s.ip=u.ip AND s.country=u.country)
 AND NOT EXISTS(SELECT FROM ip_blacklist b WHERE b.ip=u.ip)))
 AND u.assigned_at>now()-interval '3 minutes' FOR UPDATE OF u),
 filled AS (
 UPDATE route_quality q SET downloads=m.downloads,speed_mib_s=m.speed_mib_s
 FROM matched m WHERE m.speed_only AND q.probe_id=$1 AND q.protocol=$5 AND q.ip=m.ip
 AND q.node_hash=m.node_hash AND q.downloads=0 AND NOT q.recheck_requested
 RETURNING q.ip),
 archived AS (
 INSERT INTO route_quality(probe_id,ip,protocol,node_hash,paired,ping_p50_ms,ping_p95_ms,urltest_p50_ms,urltest_p95_ms,gap_p50_ms,gap_p95_ms,downloads,speed_mib_s,http_204_at)
 SELECT $1,ip,$5,node_hash,paired,ping_p50_ms,ping_p95_ms,urltest_p50_ms,urltest_p95_ms,gap_p50_ms,gap_p95_ms,downloads,speed_mib_s,
 CASE WHEN http_204_verified THEN now() END
 FROM matched WHERE paired>=3 AND (SELECT count(*) FROM matched)=$4
 ON CONFLICT(probe_id,protocol,ip,node_hash) DO UPDATE SET measured_at=now(),recheck_requested=false,
 http_204_at=excluded.http_204_at,
 paired=excluded.paired,ping_p50_ms=excluded.ping_p50_ms,ping_p95_ms=excluded.ping_p95_ms,
 urltest_p50_ms=excluded.urltest_p50_ms,urltest_p95_ms=excluded.urltest_p95_ms,
 gap_p50_ms=excluded.gap_p50_ms,gap_p95_ms=excluded.gap_p95_ms,
 downloads=CASE WHEN excluded.downloads>0 THEN excluded.downloads ELSE route_quality.downloads END,
 speed_mib_s=coalesce(excluded.speed_mib_s,route_quality.speed_mib_s)
 WHERE (excluded.http_204_at IS NOT NULL OR route_quality.http_204_at IS DISTINCT FROM route_quality.measured_at)
 AND (route_quality.recheck_requested OR
      excluded.http_204_at IS NOT NULL AND
      (route_quality.http_204_at IS DISTINCT FROM route_quality.measured_at OR route_quality.measured_at<=now()-`+qualityFreshFor+`
        OR ($6 AND (route_quality.measured_at<=now()-interval '2 hours'
             OR EXISTS(SELECT FROM matched last WHERE last.ip=excluded.ip
               AND (last.prior_quality->>'proxy_failed_at')::timestamptz>route_quality.measured_at))))))
 UPDATE `+cfg.table+` u SET batch=NULL,measured_at=CASE WHEN m.node_hash IS NULL THEN now() WHEN m.paired<3 THEN u.measured_at END,
 last_quality_attempt=CASE WHEN m.speed_only THEN u.last_quality_attempt || jsonb_build_object(
 'speed_reported_at',now(),'downloads',m.downloads,'attempts',m.attempts)
 WHEN m.node_hash IS NOT NULL THEN jsonb_build_object(
 'reported_at',now(),'paired',m.paired,'downloads',m.downloads,'failures',m.failures,'http_204_verified',m.http_204_verified) ||
 CASE
 WHEN m.http_204_verified AND COALESCE((m.failures->>'urltest')::int,0)>=3
 THEN jsonb_build_object('proxy_failed_at',now(),'proxy_failures',CASE
  WHEN (u.last_quality_attempt->>'proxy_failed_at')::timestamptz>now()-interval '2 hours'
  THEN least(coalesce((u.last_quality_attempt->>'proxy_failures')::int,0)+1,2) ELSE 1 END)
 WHEN m.http_204_verified AND m.paired>=3 THEN '{}'::jsonb
 ELSE jsonb_strip_nulls(jsonb_build_object('proxy_failed_at',u.last_quality_attempt->'proxy_failed_at',
   'proxy_failures',u.last_quality_attempt->'proxy_failures')) END ||
 CASE WHEN m.attempts IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('attempts',m.attempts) END END,
 ping_ms=CASE WHEN m.node_hash IS NULL THEN m.ping_ms WHEN m.paired<3 THEN u.ping_ms END,
 urltest_ms=CASE WHEN m.node_hash IS NULL THEN m.urltest_ms WHEN m.paired<3 THEN u.urltest_ms END
 FROM matched m WHERE u.probe_id=$1 AND u.ip=m.ip AND u.batch=$2
 AND (NOT m.speed_only OR EXISTS(SELECT FROM filled WHERE ip=m.ip))
 AND (SELECT count(*) FROM matched)=$4`, id, report.Batch, values, len(values), cfg.protocol, pool && preferredPolicyV2Enabled())
	if err != nil {
		dbError(w, err)
		return
	}
	if result.RowsAffected() == 0 {
		apiError(w, 409, "测速批次已过期或目标不匹配", nil)
		return
	}
	respond(w, 200, map[string]int64{"accepted": result.RowsAffected()})
}

type preferredChoice struct {
	ip    string
	score float64
}

func (c *preferredChoice) consider(ip string, score float64) {
	if c.ip == "" || score < c.score || (score == c.score && ip < c.ip) {
		c.ip, c.score = ip, score
	}
}

func (c preferredChoice) list() []string {
	if c.ip == "" {
		return []string{}
	}
	return []string{c.ip}
}

type publishedNodes struct {
	VerifiedAt  time.Time                    `json:"verified_at"`
	Nodes       map[string]map[string]string `json:"nodes"`
	Unconfirmed map[string]string            `json:"unconfirmed_regions,omitempty"`
	Decisions   map[string]map[string]string `json:"decisions,omitempty"`
}

func readPublishedNodes(path, protocol string) *publishedNodes {
	var snapshot struct {
		VerifiedAt  time.Time                               `json:"verified_at"`
		Nodes       map[string]map[string]map[string]string `json:"nodes"`
		Unconfirmed map[string]string                       `json:"unconfirmed_regions"`
		Decisions   map[string]map[string]map[string]string `json:"decisions"`
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &snapshot) != nil || snapshot.VerifiedAt.IsZero() {
		return nil
	}
	nodes := snapshot.Nodes[protocol]
	if nodes == nil || len(nodes) > 5 || (len(nodes) == 0 && len(snapshot.Unconfirmed) == 0) {
		return nil
	}
	for code, group := range nodes {
		switch code {
		case "HK", "JP", "SG", "GB", "US":
		default:
			return nil
		}
		if len(group) == 0 || len(group) > 2 {
			return nil
		}
		for line, value := range group {
			if ip, err := netip.ParseAddr(value); (line != "telecom" && line != "unicom") || err != nil || !ip.Is4() {
				return nil
			}
		}
	}
	decisions := make(map[string]map[string]string)
	for code, group := range nodes {
		for line := range group {
			reason := snapshot.Decisions[protocol][code][line]
			switch reason {
			case code, "HK", "kept_without_new_evidence", "pending_confirmation":
				if decisions[code] == nil {
					decisions[code] = make(map[string]string)
				}
				decisions[code][line] = reason
			}
		}
	}
	return &publishedNodes{VerifiedAt: snapshot.VerifiedAt, Nodes: nodes, Unconfirmed: snapshot.Unconfirmed, Decisions: decisions}
}

func (a *app) preferredIPs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("check_ip") {
		a.checkPreferredIPs(w, r)
		return
	}
	cfg, enabled := loadPreferredConfig(w, r)
	if cfg.protocol == "" {
		return
	}
	if !enabled {
		apiError(w, 503, "请配置优选节点及电信探针（可选联通探针）", nil)
		return
	}
	query := r.URL.Query()
	requested := strings.ToUpper(dnsCountry(query.Get("country")))
	if query.Has("country") && (requested == "" || len(query["country"]) != 1) {
		apiError(w, 422, "请提供一个有效的两位国家代码", nil)
		return
	}
	fallback := requested != "" && cfg.nodes[requested] == ""
	if requested != "" {
		code := requested
		if fallback {
			code = "HK"
		}
		cfg.nodes = map[string]string{code: cfg.nodes[code]}
	}
	scores := make(map[string]map[string]*preferredChoice)
	for code := range cfg.nodes {
		scores[code] = map[string]*preferredChoice{"telecom": {}, "unicom": {}}
	}
	quality := make(map[string]map[string]json.RawMessage)
	activeV2 := preferredPolicyV2Enabled()
	previewV2 := query.Get("shadow") == "1"
	decisions := make(map[string]map[string]preferredCandidateV2)
	v2 := make(map[string]map[string][]string)
	resultsByCountry := make(map[string]string)
	var unicomProbe any
	if cfg.unicom != "" {
		unicomProbe = cfg.unicom
	}
	rows, err := a.db.Query(r.Context(), `
 WITH templates AS (`+cfg.templates+`), profiles AS MATERIALIZED (
 SELECT n.country,q.*,`+qualityVerifiedSQL+` AS http_204_verified,
 q.measured_at>now()-`+qualityFreshFor+` AS fresh,`+qualityScoreSQL+` AS score,`+qualityScoreV2SQL+` AS latency_v2
 FROM route_quality q JOIN templates n ON n.node_hash=q.node_hash
 WHERE q.probe_id IN ($2::uuid,$3::uuid) AND q.protocol=$4
 ), live AS (
 SELECT * FROM ping_tier_samples(coalesce($3::uuid::text,''),$2::uuid::text,ARRAY(SELECT ip FROM profiles),'[]'::jsonb)
 ), downloads AS MATERIALIZED (
 SELECT DISTINCT ON (d.probe_id,d.country,d.node_hash) d.*
 FROM preferred_download_trials d
 WHERE d.probe_id IN ($2::uuid,$3::uuid) AND d.protocol=$4 AND d.source='cloudflare-4mib-v1'
 AND d.completed_at>now()-interval '6 hours'
 ORDER BY d.probe_id,d.country,d.node_hash,d.completed_at DESC
 ), results AS (
 SELECT q.*,
 coalesce(CASE WHEN q.probe_id=$2::uuid THEN l.telecom_ok ELSE l.unicom_ok END,false) AS online
 FROM profiles q LEFT JOIN live l ON l.ip=q.ip
 )
 SELECT u.country,u.probe_id::text,host(u.ip),u.score,u.online AND u.fresh AND u.http_204_verified,
 (to_jsonb(u)-ARRAY['probe_id','ip','node_hash','country','protocol','http_204_at','score']) ||
 jsonb_build_object('success_rate',u.paired/5.0,'download_success_rate',u.downloads/3.0),
 u.paired,u.latency_v2,CASE WHEN (attempt.last_quality_attempt->>'proxy_failed_at')::timestamptz
   > u.measured_at AND (attempt.last_quality_attempt @> '{"proxy_failures":2}'
    OR (attempt.last_quality_attempt->>'proxy_failed_at')::timestamptz>now()-interval '2 hours')
   THEN coalesce((attempt.last_quality_attempt->>'proxy_failures')::int,0) ELSE 0 END,
 coalesce(d.id::text,''),coalesce(CASE WHEN d.ip_a=u.ip THEN d.a_state WHEN d.ip_b=u.ip THEN d.b_state END,''),
 d.completed_at
 FROM results u
 LEFT JOIN `+cfg.table+` attempt USING(probe_id,ip,node_hash)
 LEFT JOIN downloads d ON d.probe_id=u.probe_id AND d.country=u.country AND d.node_hash=u.node_hash
 AND u.ip IN (d.ip_a,d.ip_b)
 JOIN latency_probes p ON p.id=u.probe_id AND p.enabled
 JOIN available_ip_snapshot s ON s.ip=u.ip AND s.country=u.country
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip AND l.policy_version=3
 AND u.country=COALESCE(o.country,l.country,s.country)
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)`, cfg.nodes, cfg.telecom, unicomProbe, cfg.protocol)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var code, probe, ip string
		var score float64
		var eligible bool
		var profile []byte
		var candidate preferredCandidateV2
		var failures int
		if err := rows.Scan(&code, &probe, &ip, &score, &eligible, &profile, &candidate.Paired, &candidate.Latency, &failures,
			&candidate.DownloadTrial, &candidate.Download, &candidate.DownloadAt); err != nil {
			dbError(w, err)
			return
		}
		carrier := "telecom"
		if cfg.unicom != "" && probe == cfg.unicom {
			carrier = "unicom"
		}
		if profile != nil {
			if quality[ip] == nil {
				quality[ip] = make(map[string]json.RawMessage)
			}
			quality[ip][carrier] = profile
		}
		if previewV2 || activeV2 {
			candidate.IP = ip
			candidate.classify(eligible, failures)
			resultsByCountry[ip] = code
			if decisions[ip] == nil {
				decisions[ip] = make(map[string]preferredCandidateV2)
			}
			decisions[ip][carrier] = candidate
		}
		if eligible {
			scores[code][carrier].consider(ip, score)
		}
	}
	if err := rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	results := make(map[string]map[string][]string)
	for code, group := range scores {
		results[code] = map[string][]string{"telecom": group["telecom"].list(), "unicom": group["unicom"].list()}
	}
	if previewV2 || activeV2 {
		for code := range results {
			v2[code] = map[string][]string{"telecom": {}, "unicom": {}}
		}
		for code, group := range choicesV2(resultsByCountry, decisions) {
			for carrier, choice := range group {
				v2[code][carrier] = []string{choice.IP}
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	payload := map[string]any{"protocol": cfg.protocol, "requested_country": requested, "fallback": fallback, "countries": results, "quality": quality}
	if activeV2 {
		payload["countries"] = v2
		payload["policy_version"] = 2
	}
	if previewV2 {
		payload["shadow"] = map[string]any{"legacy": results, "v2": v2, "evidence": decisions}
	}
	if requested == "" && query.Get("published") == "1" {
		published := readPublishedNodes(a.publishedNodesPath, cfg.protocol)
		payload["published"] = published
		ips := make([]string, 0, len(quality)+10)
		for ip := range quality {
			ips = append(ips, ip)
		}
		if published != nil {
			for _, group := range published.Nodes {
				for _, ip := range group {
					ips = append(ips, ip)
				}
			}
		}
		var info json.RawMessage
		err := a.db.QueryRow(r.Context(), `
 SELECT coalesce(jsonb_object_agg(host(ip),jsonb_build_object('provider',provider,'asn',asn,'country',country)), '{}')
 FROM available_ip_snapshot WHERE ip=ANY($1::text[]::inet[])`, ips).Scan(&info)
		if err != nil {
			dbError(w, err)
			return
		}
		payload["ip_info"] = info
	}
	respond(w, 200, payload)
}
