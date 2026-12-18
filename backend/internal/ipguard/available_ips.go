package ipguard

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

type ipCheck struct {
	Protocol  string    `json:"protocol"`
	Delay     int       `json:"delay_ms"`
	NodeID    string    `json:"node_id"`
	NodeName  string    `json:"node_name"`
	CheckedAt time.Time `json:"checked_at"`
}

type availableIP struct {
	Country     string                `json:"-"`
	ASN         string                `json:"asn"`
	Provider    string                `json:"provider"`
	IP          string                `json:"ip"`
	Checks      []ipCheck             `json:"checks"`
	ProbeDelays []probeIPDelay        `json:"probe_delays"`
	SpeedTest   *availableIPSpeedTest `json:"speed_test"`
	SpeedPassed bool                  `json:"speed_passed"`
	NodeDNS     string                `json:"node_dns_status"`
	URLDNS      string                `json:"url_dns_status"`
}

type probeIPDelay struct {
	WindowEnd           time.Time            `json:"window_end"`
	SampleWindowSeconds int                  `json:"sample_window_seconds"`
	Mode                string               `json:"mode"`
	TCPPort             int                  `json:"tcp_port"`
	Samples             []latencyProbeResult `json:"samples"`
	Online              bool                 `json:"online"`
	Fresh               bool                 `json:"fresh"`
	ProbeID             string               `json:"probe_id"`
	Name                string               `json:"name"`
	DelayMS             *float64             `json:"delay_ms"`
	Success             *bool                `json:"success"`
	CheckedAt           *time.Time           `json:"checked_at"`
}

// One bulk write per round; completed probes also survive a manual stop.
// In-flight canceled probes are absent from Results and never invalidate an IP.
func (a *app) saveIPResults(ctx context.Context, job scanJob) error {
	return a.saveIPPoolResults(ctx, job, false)
}

func (a *app) saveIPPoolResults(ctx context.Context, job scanJob, successesOnly bool) error {
	if len(job.Results) == 0 || job.ConfigHash == "" || job.FinishedAt == nil {
		return a.saveScanRecord(ctx, &job, nil)
	}
	data, err := json.Marshal(job.Results)
	if err != nil {
		return err
	}
	if successesOnly && job.Success == 0 {
		return a.saveScanRecord(ctx, &job, data)
	}
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// An in-flight round for a replaced configuration may remain in history,
	// but must not overwrite the current pool or disable its ranges.
	var current bool
	if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM nodes WHERE enabled AND share_uri<>'' AND md5(share_uri)=$1)", job.ConfigHash).Scan(&current); err != nil {
		return err
	}
	if !current {
		_ = tx.Rollback(ctx)
		return a.saveScanRecord(ctx, &job, data)
	}
	_, err = tx.Exec(ctx, `INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at,config_hash,certificate)
 SELECT $1,r.ip::inet,r.status='success',r.delay_ms,$3,$4,COALESCE(r.certificate,'{}'::jsonb)
 FROM jsonb_to_recordset($2::jsonb) AS r(ip text,status text,delay_ms integer,certificate jsonb)
 WHERE r.status IN ('success','failed') AND (NOT $5 OR r.status='success')
 ON CONFLICT(protocol,ip) DO UPDATE SET available=excluded.available,
 delay_ms=excluded.delay_ms,checked_at=excluded.checked_at,config_hash=excluded.config_hash,
 certificate=CASE WHEN node_ip_pool.config_hash=excluded.config_hash
 AND node_ip_pool.certificate->>'status'='invalid'
 AND COALESCE(excluded.certificate->>'status','') NOT IN ('passed','not_required','invalid')
 THEN node_ip_pool.certificate ELSE excluded.certificate END
 WHERE node_ip_pool.checked_at<=excluded.checked_at`, job.Protocol, string(data), job.FinishedAt, job.ConfigHash, successesOnly)
	if err != nil {
		return err
	}
	if !successesOnly {
		if err = a.disableEmptyNetworks(ctx, tx, job); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if successesOnly {
		return a.saveScanRecord(ctx, &job, data)
	}
	if job.Input.Source == "asn_region" {
		if err = a.updateASNSeedStats(ctx, job); err != nil {
			log.Printf("更新 ASN 响应前缀统计失败 job=%s: %v", job.ID, err)
		}
	}
	// /24 invalidation is an optimization; if it fails, keep the valid scan
	// results and let the next round retry the marker. ASN region batches scan
	// arbitrary provider space, so a /24 without a gRPC success is not evidence
	// of a dead block.
	if job.Input.Source != "asn_region" {
		if err = a.markDeadPrefixes(ctx, job); err != nil {
			log.Printf("标记失效 /24 失败 job=%s: %v", job.ID, err)
		}
	}
	// The same round is kept as a record so it can be reopened from the list.
	return a.saveScanRecord(ctx, &job, data)
}

func (a *app) availableIPs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	args := []any{q.Get("search"), q.Get("protocol"), q.Get("region"), q.Get("provider")}
	for _, key := range []string{"node_dns_status", "url_dns_status"} {
		switch q.Get(key) {
		case "", "all", "synced", "not_synced", "disabled", "unknown":
		default:
			apiError(w, 422, "无效的 DNS 筛选状态", nil)
			return
		}
	}
	var dnsIPs []string
	if node, url := q.Get("node_dns_status"), q.Get("url_dns_status"); (node != "" && node != "all") || (url != "" && url != "all") {
		rows, err := a.db.Query(r.Context(), availableIPCandidatesSQL+" SELECT host(ip) FROM filtered", args...)
		if err != nil {
			dbError(w, err)
			return
		}
		candidates := []availableIP{}
		for rows.Next() {
			var item availableIP
			if err = rows.Scan(&item.IP); err != nil {
				rows.Close()
				dbError(w, err)
				return
			}
			candidates = append(candidates, item)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			dbError(w, err)
			return
		}
		if err = a.availableIPDNSSyncStatus(r.Context(), candidates); err != nil {
			dbError(w, err)
			return
		}
		dnsIPs = []string{}
		for _, item := range candidates {
			if (node == "" || node == "all" || item.NodeDNS == node) && (url == "" || url == "all" || item.URLDNS == url) {
				dnsIPs = append(dnsIPs, item.IP)
			}
		}
	}
	args = append(args, dnsIPs)
	const candidatesSQL = availableIPCandidatesSQL + `, dns_filtered AS (
 SELECT * FROM filtered WHERE $5::inet[] IS NULL OR ip=ANY($5::inet[])
)`
	p, ok := a.listPage(w, r, 20, candidatesSQL+" SELECT count(*) FROM dns_filtered", args...)
	if !ok {
		return
	}
	var facets []byte
	if err := a.db.QueryRow(r.Context(), availableIPCandidatesSQL+` SELECT json_build_object(
 'allTotal',(SELECT count(*) FROM candidates),
 'countries',(SELECT COALESCE(json_agg(country ORDER BY country),'[]') FROM (SELECT DISTINCT country FROM candidates WHERE country<>'') c),
 'providers',(SELECT COALESCE(json_agg(provider ORDER BY provider),'[]') FROM (SELECT DISTINCT provider FROM candidates WHERE provider<>'') c))`, args[:4]...).Scan(&facets); err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("X-List-Meta", base64.StdEncoding.EncodeToString(facets))
	order, ranking := "info.ip", ""
	direction := "ASC"
	if q.Get("direction") == "desc" {
		direction = "DESC"
	}
	switch q.Get("sort") {
	case "speed_test":
		ranking = ` LEFT JOIN available_ip_speed_tests rank ON rank.ip=info.ip AND rank.success`
		order = "rank.speed_mib_s " + direction + " NULLS LAST, info.ip"
	case "checked_at":
		order = "info.last_checked_at " + direction + " NULLS LAST, info.ip"
	case "probe_delay":
		ranking = ` LEFT JOIN LATERAL (
 SELECT avg(latest.delay_ms) AS value FROM latency_probes p
 CROSS JOIN LATERAL (
  SELECT delay_ms,success,checked_at FROM latency_probe_results
  WHERE probe_id=p.id AND ip=info.ip AND mode=p.mode AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
  AND checked_at>now()-interval '30 days'
  ORDER BY checked_at DESC,id DESC LIMIT 1
 ) latest
 WHERE ` + probeOnlineSQL + ` AND latest.success
 AND latest.checked_at>now()-make_interval(secs=>(p.interval_seconds + CEIL((SELECT count(*) FROM (` + probeTargetPoolSQL + `) t)::numeric / p.concurrency)::integer * (CEIL(p.timeout_ms::numeric/1000)::integer+2) + 30)*2)
) rank ON true`
		order = "rank.value " + direction + " NULLS LAST, info.ip"
	}
	rows, err := a.db.Query(r.Context(), candidatesSQL+`, selected AS MATERIALIZED (
 SELECT info.*,row_number() OVER (ORDER BY `+order+`) AS position
 FROM dns_filtered info `+ranking+` ORDER BY `+order+` LIMIT $6 OFFSET $7)
 SELECT host(s.ip),s.asn,s.provider,s.checks::text,s.country
 FROM selected s ORDER BY s.position`, append(args, p.Size, p.Offset())...)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	items := []availableIP{}
	for rows.Next() {
		var ip, asn, provider, checksRaw, country string
		if err = rows.Scan(&ip, &asn, &provider, &checksRaw, &country); err != nil {
			dbError(w, err)
			return
		}
		items = append(items, availableIP{IP: ip, ASN: asn, Provider: provider, Country: country, Checks: decodeSnapshotChecks(checksRaw)})
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	ips := make([]string, 0, len(items))
	for _, item := range items {
		ips = append(ips, item.IP)
	}
	if len(ips) == 0 {
		respond(w, 200, items)
		return
	}
	probeRows, err := a.db.Query(r.Context(), availableIPProbesSQL, ips)
	if err != nil {
		dbError(w, err)
		return
	}
	defer probeRows.Close()
	itemsByIP := make(map[string]*availableIP, len(items))
	for i := range items {
		itemsByIP[items[i].IP] = &items[i]
		items[i].ProbeDelays = []probeIPDelay{}
	}
	for probeRows.Next() {
		var ip string
		var delay probeIPDelay
		var samples []byte
		if err = probeRows.Scan(&ip, &delay.ProbeID, &delay.Name, &delay.Mode, &delay.TCPPort, &delay.DelayMS, &delay.Success, &delay.CheckedAt, &delay.Online, &delay.Fresh, &samples, &delay.SampleWindowSeconds, &delay.WindowEnd); err != nil {
			dbError(w, err)
			return
		}
		if err = json.Unmarshal(samples, &delay.Samples); err != nil {
			dbError(w, err)
			return
		}
		if item := itemsByIP[ip]; item != nil {
			item.ProbeDelays = append(item.ProbeDelays, delay)
		}
	}
	if err = probeRows.Err(); err != nil {
		dbError(w, err)
		return
	}
	speedRows, err := a.db.Query(r.Context(), `SELECT host(ip),duration_ms,speed_mib_s,checked_at,success,last_success_at,measurement_engine,real_latency_ms,first_http_ms,reused_http_ms,failure_kind
 FROM available_ip_speed_tests WHERE ip=ANY($1::inet[])`, ips)
	if err != nil {
		dbError(w, err)
		return
	}
	defer speedRows.Close()
	for speedRows.Next() {
		var ip string
		var result availableIPSpeedTest
		if err = speedRows.Scan(&ip, &result.Duration, &result.SpeedMiBs, &result.CheckedAt, &result.Success, &result.LastSuccessAt, &result.Engine, &result.LatencyMS, &result.FirstMS, &result.ReusedMS, &result.FailureKind); err != nil {
			dbError(w, err)
			return
		}
		if item := itemsByIP[ip]; item != nil {
			item.SpeedTest = &result
		}
	}
	if err = speedRows.Err(); err != nil {
		dbError(w, err)
		return
	}
	if err = a.availableIPSpeedStatus(items); err != nil {
		dbError(w, err)
		return
	}
	if err = a.availableIPDNSSyncStatus(r.Context(), items); err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, items)
}

// Each latest lookup is bounded by the measurement index and LIMIT 1. A global
// DISTINCT ON can be rescanned once per target by a nested-loop plan.
// 目标池大小取自 list_counters 的 probe_targets（每分钟由 worker 刷新）。直接对
// probeTargetPoolSQL 求 count 需要扫 40 万行的 node_ip_pool 视图，实测 295ms/次，
// 而这段 SQL 在每个可用 IP 列表请求里都会执行。
const availableIPProbesSQL = `WITH targets AS (
 SELECT ip FROM unnest($1::inet[]) AS selected(ip)
), probes AS MATERIALIZED (
 SELECT p.*, (interval_seconds + CEIL(GREATEST(COALESCE((SELECT value FROM list_counters WHERE name='probe_targets'),0),1)::numeric / concurrency)::integer * (CEIL(timeout_ms::numeric/1000)::integer+2) + 30) AS sample_window
 FROM latency_probes p WHERE p.enabled
)
SELECT host(t.ip),p.id::text,p.name,p.mode,p.tcp_port,l.delay_ms,l.success,l.checked_at,` + probeOnlineSQL + `,
COALESCE(l.checked_at>now()-make_interval(secs=>p.sample_window*2),false),
COALESCE(recent.samples,'[]'::jsonb),p.sample_window,now()
FROM probes p CROSS JOIN targets t
LEFT JOIN LATERAL (
 SELECT delay_ms,success,checked_at FROM latency_probe_results
 WHERE probe_id=p.id AND ip=t.ip AND mode=p.mode AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END
 AND checked_at>now()-interval '30 days'
 ORDER BY checked_at DESC,id DESC LIMIT 1
) l ON true
LEFT JOIN LATERAL (
 SELECT jsonb_agg(sample ORDER BY sample.checked_at,sample.id) AS samples FROM (` + availableIPRecentProbeSamplesSQL + `) sample
) recent ON true
ORDER BY t.ip,p.created_at`

const availableIPRecentProbeSamplesSQL = `SELECT id,host(ip) AS ip,delay_ms,success,checked_at FROM latency_probe_results
 WHERE probe_id=p.id AND ip=t.ip AND mode=p.mode AND tcp_port=CASE WHEN p.mode='tcp' THEN p.tcp_port ELSE 0 END AND checked_at>=date_trunc('minute',now())-interval '17 minutes'
 ORDER BY checked_at DESC,id DESC LIMIT 256`

// The candidate set is the worker's pre-aggregated snapshot, so filtering,
// counting and paging never re-evaluate the multi-million-row connectivity
// table. Snapshot columns are named like the previous CTE output to keep the
// DNS pre-filter, facet and existence queries below unchanged.
const availableIPCandidatesSQL = `WITH candidates AS MATERIALIZED (
 SELECT s.ip,s.asn,s.provider,s.country,s.protocols,s.checks,s.last_checked_at FROM available_ip_snapshot s WHERE family(s.ip)=4
), filtered AS (
 SELECT c.* FROM candidates c WHERE
 ($1='' OR position(lower($1) in lower(host(c.ip)||' '||c.asn||' '||c.provider||' 协议共用 IP 池'))>0)
 AND ($2='' OR $2='all' OR c.protocols @> ARRAY[$2::text])
 AND ($3='' OR $3='all' OR ($3='unknown' AND c.country='') OR c.country=$3)
 AND ($4='' OR $4='all' OR ($4='missing' AND c.provider='') OR c.provider=substring($4 from 10))
)`

// IP ownership metadata is shared across node templates. Prefer the most
// specific enabled range with metadata; leave unknown information empty.
const networkInfoJoin = ` LEFT JOIN LATERAL (
 SELECT w.asn,w.provider FROM networks w
 WHERE w.enabled AND s.ip <<= w.cidr AND (w.asn<>'' OR w.provider<>'')
 ORDER BY masklen(w.cidr) DESC,w.updated_at DESC,w.id LIMIT 1
) info ON true `
