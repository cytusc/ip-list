package ipguard

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
)

func (a *app) registerPreferredIPs(mux *http.ServeMux) {
	mux.Handle("GET /available-ips/preferred", a.protected(http.HandlerFunc(a.preferredIPs)))
	mux.HandleFunc("POST /probe-agent/urltest/claim", a.claimURLTest)
	mux.HandleFunc("POST /probe-agent/urltest/results", a.reportURLTest)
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
		cfg.telecom == cfg.unicom || validate.Var(cfg.telecom, "uuid") != nil || validate.Var(cfg.unicom, "uuid") != nil {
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
	IP   string `json:"ip"`
	Node string `json:"node"`
}

type URLTestTask struct {
	Batch     string          `json:"batch"`
	Interface string          `json:"interface_name"`
	Targets   []URLTestTarget `json:"targets"`
}

type URLTestSample struct {
	IP    string  `json:"ip"`
	Ping  float64 `json:"ping_ms"`
	Delay int     `json:"urltest_ms"`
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
	if !enabled || (id != cfg.telecom && id != cfg.unicom) {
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

func (a *app) claimURLTest(w http.ResponseWriter, r *http.Request) {
	cfg, id := a.urlTestProbe(w, r)
	if id == "" {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	rows, err := a.db.Query(r.Context(), `
 WITH templates AS MATERIALIZED (`+cfg.templates+`), job AS (
 SELECT gen_random_uuid() AS batch,interface_name FROM latency_probes WHERE id=$2 AND enabled
 ), candidates AS (
 SELECT s.ip,s.country,n.node_hash FROM available_ip_snapshot s JOIN templates n ON n.country=s.country
 LEFT JOIN `+cfg.table+` u ON u.probe_id=$2 AND u.ip=s.ip
 WHERE family(s.ip)=4 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 AND (u.assigned_at IS NULL OR u.assigned_at < now()-interval '30 minutes'
      OR (u.batch IS NOT NULL AND u.assigned_at < now()-interval '3 minutes')
      OR (u.country,u.node_hash) IS DISTINCT FROM (s.country,n.node_hash))
 ORDER BY u.assigned_at NULLS FIRST,s.ip LIMIT 16
 ), claimed AS (
 INSERT INTO `+cfg.table+` AS old(probe_id,ip,country,node_hash,batch,assigned_at)
 SELECT $2,c.ip,c.country,c.node_hash,j.batch,now() FROM candidates c CROSS JOIN job j
 ON CONFLICT(probe_id,ip) DO UPDATE SET country=excluded.country,node_hash=excluded.node_hash,
 batch=excluded.batch,assigned_at=now(),
 measured_at=CASE WHEN (old.country,old.node_hash)=(excluded.country,excluded.node_hash) THEN old.measured_at END
 WHERE old.assigned_at < now()-interval '3 minutes' OR (old.country,old.node_hash) IS DISTINCT FROM (excluded.country,excluded.node_hash)
 RETURNING ip,country,batch
 )
 SELECT j.batch::text,j.interface_name,host(c.ip),n.share_uri FROM claimed c
 JOIN job j ON j.batch=c.batch JOIN templates n ON n.country=c.country`, cfg.nodes, id)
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
	for _, sample := range report.Samples {
		ip, ok := canonicalIP(sample.IP)
		if !ok || ip != sample.IP || seen[ip] || sample.Ping < 0 || sample.Ping > 60000 ||
			sample.Delay < 0 || sample.Delay > 60000 || (sample.Ping == 0) != (sample.Delay == 0) {
			apiError(w, 422, "无效的配对结果", nil)
			return
		}
		seen[ip] = true
	}
	result, err := a.db.Exec(r.Context(), `
 WITH samples AS (SELECT * FROM jsonb_to_recordset($3::jsonb) AS x(ip inet,ping_ms float8,urltest_ms int)),
 matched AS (SELECT u.ip,x.ping_ms,x.urltest_ms FROM `+cfg.table+` u JOIN samples x ON u.ip=x.ip
 WHERE u.probe_id=$1 AND u.batch=$2 AND u.assigned_at>now()-interval '3 minutes' FOR UPDATE OF u)
 UPDATE `+cfg.table+` u SET batch=NULL,measured_at=now(),ping_ms=m.ping_ms,urltest_ms=m.urltest_ms
 FROM matched m WHERE u.probe_id=$1 AND u.ip=m.ip AND u.batch=$2
 AND (SELECT count(*) FROM matched)=$4`, id, report.Batch, report.Samples, len(report.Samples))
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

type preferredScores struct {
	telecom, unicom map[string]float64
}

func orderedIPs(scores map[string]float64) []string {
	ips := make([]string, 0, len(scores))
	for ip := range scores {
		ips = append(ips, ip)
	}
	sort.Slice(ips, func(left, right int) bool {
		first, second := ips[left], ips[right]
		if scores[first] == scores[second] {
			return first < second
		}
		return scores[first] < scores[second]
	})
	return ips
}

func (scores preferredScores) lists() map[string][]string {
	both := make(map[string]float64)
	for ip, score := range scores.telecom {
		if other, ok := scores.unicom[ip]; ok {
			both[ip] = max(score, other)
		}
	}
	return map[string][]string{"telecom": orderedIPs(scores.telecom), "unicom": orderedIPs(scores.unicom), "all": orderedIPs(both)}
}

func (a *app) preferredIPs(w http.ResponseWriter, r *http.Request) {
	cfg, enabled := loadPreferredConfig(w, r)
	if cfg.protocol == "" {
		return
	}
	if !enabled {
		apiError(w, 503, "请配置优选节点及电信、联通探针", nil)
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
	scores := make(map[string]preferredScores)
	for code := range cfg.nodes {
		scores[code] = preferredScores{make(map[string]float64), make(map[string]float64)}
	}
	rows, err := a.db.Query(r.Context(), `
 WITH templates AS (`+cfg.templates+`)
 SELECT u.country,u.probe_id::text,host(u.ip),u.ping_ms,u.urltest_ms,
        COALESCE(o.region,l.location->>'region',''),COALESCE(o.city,l.location->>'city','')
 FROM `+cfg.table+` u JOIN templates n ON n.country=u.country AND n.node_hash=u.node_hash
 JOIN latency_probes p ON p.id=u.probe_id AND p.enabled
 JOIN available_ip_snapshot s ON s.ip=u.ip AND s.country=u.country
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip AND l.policy_version=3
 WHERE u.probe_id IN ($2,$3) AND u.measured_at > now()-interval '24 hours'
 AND u.ping_ms>0 AND u.urltest_ms>0 AND u.country=COALESCE(o.country,l.country,s.country)
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)`, cfg.nodes, cfg.telecom, cfg.unicom)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var code, probe, ip, region, city string
		var ping, url float64
		if err := rows.Scan(&code, &probe, &ip, &ping, &url, &region, &city); err != nil {
			dbError(w, err)
			return
		}
		maxPing, maxGap := ProtocolURLTestLimits(cfg.protocol, code, region, city)
		gap := math.Abs(url - ping)
		if ping > maxPing || gap > maxGap {
			continue
		}
		target := scores[code].telecom
		if probe == cfg.unicom {
			target = scores[code].unicom
		}
		target[ip] = ping + gap
	}
	if err := rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	results := make(map[string]map[string][]string)
	for code, group := range scores {
		results[code] = group.lists()
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, map[string]any{"protocol": cfg.protocol, "requested_country": requested, "fallback": fallback, "countries": results})
}
