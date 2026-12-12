package ipguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const dnsLockID int64 = 74281934
const dnsReconcile = "云端或本地记录可能只完成了一部分；自动同步已暂停。请先预览并核对云端，再手动同步。"
const dnsOutcomeTimeout = 5 * time.Second
const dnsHistoryTimeout = 2 * time.Second
const dnsMonitorUnavailable = "依据探针离线或缺少新鲜采样，暂停全部 DNS 同步并保留原解析"

type dnsReport struct {
	Mode       string     `json:"mode"`
	Domain     string     `json:"domain"`
	Config     dnsConfig  `json:"config"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
	Warning    string     `json:"warning,omitempty"`
	// Interrupted marks a run stopped by a service restart or the per-run
	// deadline. It is not a DNS or node failure and must stay out of Error.
	Interrupted            bool                 `json:"interrupted,omitempty"`
	ReconciliationRequired bool                 `json:"reconciliation_required,omitempty"`
	Records                []dnsPlanRecord      `json:"records,omitempty"`
	Candidates             []dnsCandidate       `json:"candidates,omitempty"`
	WebsiteProbeSummary    *websiteProbeSummary `json:"website_probe_summary,omitempty"`
}

// compact drops the two potentially large plan lists. Current settings keep
// them for the records/candidates tabs; older history only needs summary fields.
// The newest sync snapshot keeps only its applied records for available-IP DNS
// status; per-IP candidates are never read from history.
func (r dnsReport) compact() dnsReport {
	r.Records = nil
	r.Candidates = nil
	return r
}

// History keeps the applied records of the newest sync snapshot because the
// available-IP page matches them; per-IP candidates are never read from history.
func dnsHistoryReport(r dnsReport) dnsReport {
	h := r.compact()
	if r.Mode == "sync" {
		if r.ReconciliationRequired {
			// Both API implementations would otherwise display pre-write Current
			// values as published. Keep only records actually confirmed by this run.
			if h.Error == "" {
				h.Error = dnsReconcile
			}
			for _, rec := range r.Records {
				if rec.Applied {
					h.Records = append(h.Records, rec)
				}
			}
		} else {
			h.Records = r.Records
		}
	}
	return h
}

func dnsInterruption(runErr, err error) (string, bool) {
	switch runErr {
	case context.Canceled:
		return "任务因服务重启或停机而中断，本轮未完成；已完成的云端写入保持不变，重启后立即重新核对", true
	case context.DeadlineExceeded:
		return "本轮 DNS 同步达到执行时限，下轮重新核对", true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("DNS 同步子请求超时，下轮重新核对：%v", err), true
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Sprintf("DNS 同步子请求取消，下轮重新核对：%v", err), true
	}
	return "", false
}

func (a *app) loadDNSConfig(ctx context.Context) (dnsConfig, error) {
	var raw []byte
	var c dnsConfig
	err := a.db.QueryRow(ctx, "SELECT config FROM dns_settings WHERE id").Scan(&raw)
	if err == nil {
		err = json.Unmarshal(raw, &c)
		c.normalizeAnswerLimit()
	}
	// Upgrade legacy website policies using their existing scan target. The
	// effective URL is returned to the UI and stored in subsequent reports.
	if err == nil && c.WebsiteEnabled && c.WebsiteURL == "" {
		err = a.db.QueryRow(ctx, "SELECT COALESCE((SELECT url FROM cf_targets ORDER BY last_checked_at DESC NULLS LAST,created_at DESC LIMIT 1),'')").Scan(&c.WebsiteURL)
	}
	return c, err
}

// This session lock serializes cloud runs, policy edits and queue requests,
// including across multiple API processes. Never return a locked pool session.
func (a *app) dnsLock(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := a.db.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", dnsLockID).Scan(&locked); err != nil {
		conn.Release()
		return nil, err
	}
	if !locked {
		conn.Release()
		return nil, fmt.Errorf("DNS 任务正在执行，请等待完成")
	}
	return conn, nil
}
func dnsUnlock(conn *pgxpool.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", dnsLockID); err != nil {
		_ = conn.Conn().Close(ctx)
	}
	conn.Release()
}

func (a *app) getDNS(w http.ResponseWriter, r *http.Request) {
	c, err := a.loadDNSConfig(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	var running bool
	var requested string
	var next time.Time
	var report []byte
	reportColumn := "report"
	if r.URL.Query().Get("summary") == "1" {
		reportColumn = `(report-'records'-'candidates') || jsonb_build_object('candidate_count',jsonb_array_length(COALESCE(report->'candidates','[]'::jsonb)))`
	}
	err = a.db.QueryRow(r.Context(), "SELECT running,requested,next_run_at,"+reportColumn+" FROM dns_settings WHERE id").Scan(&running, &requested, &next, &report)
	if err != nil {
		dbError(w, err)
		return
	}
	history := []byte("[]")
	if r.URL.Query().Get("summary") != "1" {
		err = a.db.QueryRow(r.Context(), `SELECT COALESCE(json_agg(h),'[]') FROM (SELECT id,started_at,report FROM dns_sync_runs ORDER BY id DESC LIMIT 10) h`).Scan(&history)
	}
	if err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, map[string]any{"config": c, "credentials_ready": dnsCredentialsReady(c.Provider), "running": running, "requested": requested, "next_run_at": next, "report": json.RawMessage(report), "history": json.RawMessage(history)})
}

// Return only the visible rows of a report, never the full reports of every
// historical run. History needs just the small summary fields.
func (a *app) listDNSItems(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	var countSQL, dataSQL string
	switch kind {
	case "history":
		countSQL = "SELECT count(*) FROM dns_sync_runs"
		dataSQL = `SELECT COALESCE(json_agg(h),'[]') FROM (SELECT id,started_at,report-'records'-'candidates' AS report FROM dns_sync_runs ORDER BY id DESC LIMIT $1 OFFSET $2) h`
	case "records", "candidates":
		source := ` FROM dns_settings CROSS JOIN LATERAL jsonb_array_elements(COALESCE(report->'` + kind + `','[]'::jsonb)) WITH ORDINALITY AS e(value,ord) WHERE id`
		countSQL = `SELECT count(*)` + source
		dataSQL = `SELECT COALESCE(jsonb_agg(value ORDER BY ord),'[]'::jsonb) FROM (SELECT value,ord` + source + ` ORDER BY ord LIMIT $1 OFFSET $2) selected`
	default:
		apiError(w, 404, "列表不存在", nil)
		return
	}
	p, ok := a.listPage(w, r, 50, countSQL)
	if !ok {
		return
	}
	var data json.RawMessage
	if err := a.db.QueryRow(r.Context(), dataSQL, p.Size, p.Offset()).Scan(&data); err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, data)
}
func cfTargetName(raw string) string {
	name := strings.TrimSpace(raw)
	for _, prefix := range []string{"https://", "http://"} {
		name = strings.TrimPrefix(name, prefix)
	}
	if cut := strings.IndexAny(name, "/?#"); cut >= 0 {
		name = name[:cut]
	}
	if name == "" {
		name = "website"
	}
	if runes := []rune(name); len(runes) > 100 {
		name = string(runes[:100])
	}
	return name
}

func (a *app) saveDNS(w http.ResponseWriter, r *http.Request) {
	var c dnsConfig
	if !decode(w, r, &c) {
		return
	}
	if err := c.validate(); err != nil {
		apiError(w, 422, err.Error(), nil)
		return
	}
	if c.ProbeID != "" {
		var exists bool
		if err := a.db.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM latency_probes WHERE id=$1 AND enabled)", c.ProbeID).Scan(&exists); err != nil {
			dbError(w, err)
			return
		}
		if !exists {
			apiError(w, 422, "所选探针不存在或已停用", nil)
			return
		}
	}
	conn, err := a.dnsLock(r.Context())
	if err != nil {
		apiError(w, 409, err.Error(), nil)
		return
	}
	defer dnsUnlock(conn)
	if c.WebsiteEnabled {
		if _, err = conn.Exec(r.Context(), `INSERT INTO cf_targets(name,url) VALUES($1,$2) ON CONFLICT(url) DO NOTHING`, cfTargetName(c.WebsiteURL), c.WebsiteURL); err != nil {
			dbError(w, err)
			return
		}
	}
	raw, _ := json.Marshal(c)
	_, err = conn.Exec(r.Context(), "UPDATE dns_settings SET config=$1,requested='',next_run_at=now()+make_interval(secs=>$2) WHERE id", string(raw), c.Interval)
	if err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func (a *app) requestDNS(w http.ResponseWriter, r *http.Request) {
	mode := r.PathValue("mode")
	if mode != "preview" && mode != "sync" {
		apiError(w, 404, "未知 DNS 操作", nil)
		return
	}
	c, err := a.loadDNSConfig(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	if !dnsCredentialsReady(c.Provider) {
		apiError(w, 422, fmt.Sprintf("请先在服务器配置 %s 凭据并重启 Go worker", dnsProviderLabel(c.Provider)), nil)
		return
	}
	conn, err := a.dnsLock(r.Context())
	if err != nil {
		apiError(w, 409, err.Error(), nil)
		return
	}
	defer dnsUnlock(conn)
	tag, err := conn.Exec(r.Context(), "UPDATE dns_settings SET requested=$1 WHERE id AND requested=''", mode)
	if err != nil {
		dbError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		apiError(w, 409, "DNS 任务已排队，请等待完成", nil)
		return
	}
	respond(w, 202, map[string]bool{"ok": true})
}

func (a *app) maintainDNS(ctx context.Context) {
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for {
		a.runDNSOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
func (a *app) runDNSOnce(ctx context.Context) {
	conn, err := a.dnsLock(ctx)
	if err != nil {
		return
	}
	defer dnsUnlock(conn)
	var requested, activeMode, activeStart, configVersion string
	var activeConfig []byte
	var due, running, held bool
	err = conn.QueryRow(ctx, `SELECT requested,(config->>'enabled')::boolean AND next_run_at<=now(),running,
 COALESCE((report->>'reconciliation_required')::boolean,false),COALESCE(report->>'active_mode',''),COALESCE(report->>'active_started_at',''),
 COALESCE(report->'active_config','{}'::jsonb),md5(config::text)
 FROM dns_settings WHERE id AND (running OR requested<>'' OR ((config->>'enabled')::boolean AND next_run_at<=now()))`).Scan(&requested, &due, &running, &held, &activeMode, &activeStart, &activeConfig, &configVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return // Idle: avoid extracting metadata from a large report every five seconds.
	}
	if err != nil {
		log.Printf("DNS 调度状态读取失败: %v", err)
		return
	}
	if !running && !dnsRunAllowed(requested, due, held) {
		return
	}
	c, err := a.loadDNSConfig(ctx)
	if err != nil {
		log.Printf("DNS 配置读取失败: %v", err)
		return
	}
	if running {
		// We now hold the session advisory lock. A predecessor lost its lock
		// without a confirmed finish; its provider effects cannot be inferred.
		// A control-plane policy edit may have happened since the claim. Do
		// not label a stale run with today's domain (legacy claims had none).
		var captured dnsConfig
		if err := json.Unmarshal(activeConfig, &captured); err != nil {
			log.Printf("DNS 遗留任务配置不可识别，无法确认旧域名: %v", err)
		}
		prior := dnsAbandonedReport(captured, activeMode, activeStart, held, time.Now().UTC())
		a.finishDNSRun(ctx, conn, prior, c.Interval, activeStart)
		return // Never execute a provider operation as part of recovery.
	}
	queued := requested
	if requested == "" {
		requested = "sync"
	}
	report := dnsReport{Mode: requested, Domain: c.Domain, Config: c, StartedAt: time.Now().UTC(), Records: []dnsPlanRecord{}, Candidates: []dnsCandidate{}}
	key := report.StartedAt.Format(time.RFC3339Nano)
	tag, err := conn.Exec(ctx, `UPDATE dns_settings SET running=true,requested='',report=report ||
 jsonb_build_object('active_mode',$1::text,'active_started_at',$2::text,'active_config',config)
 WHERE id AND NOT running AND requested=$3 AND md5(config::text)=$4`, requested, key, queued, configVersion)
	if err != nil || tag.RowsAffected() != 1 {
		log.Printf("DNS 任务未取得执行标记，未调用云端: mode=%s started_at=%s err=%v", requested, key, err)
		return
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err = c.validate(); err == nil {
		err = a.executeDNSWithFence(runCtx, c, &report, nil, func(ctx context.Context) error {
			// Check on the very session holding the lock, never a replacement
			// connection. Do not keep publishing if that session has died.
			var owned bool
			if e := conn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM dns_settings WHERE id AND running AND report->>'active_started_at'=$1 AND md5(config::text)=$2)`, key, configVersion).Scan(&owned); e != nil {
				return fmt.Errorf("无法确认 DNS 任务仍持锁: %w", e)
			}
			if !owned {
				return errors.New("DNS 任务执行标记或配置已更换")
			}
			return nil
		})
	}
	retry := c.Interval
	if err != nil {
		message, interrupted := dnsInterruption(runCtx.Err(), err)
		if interrupted {
			report.Interrupted = true
			report.Warning = message
			retry = 5
		} else {
			report.Error = err.Error()
		}
	}
	if report.ReconciliationRequired || (held && (requested != "sync" || err != nil)) {
		// Preview and a failed manual run cannot clear an outstanding hold.
		report.ReconciliationRequired = true
		report.Warning = dnsReconcile
		if err != nil && report.Error == "" {
			report.Warning += " 原因：" + err.Error()
		}
		retry = c.Interval
	}
	finished := time.Now().UTC()
	report.FinishedAt = &finished
	a.finishDNSRun(ctx, conn, report, retry, key)
}

func dnsRunAllowed(requested string, due, held bool) bool {
	return requested == "preview" || requested == "sync" || (requested == "" && due && !held)
}

func dnsAbandonedReport(c dnsConfig, mode, activeStart string, held bool, now time.Time) dnsReport {
	started, err := time.Parse(time.RFC3339Nano, activeStart)
	if err != nil {
		started = now // Legacy workers recorded no start; this is detection time.
	}
	if mode != "preview" {
		mode = "sync" // Legacy running flags did not distinguish preview from publish.
		held = true
	}
	r := dnsReport{Mode: mode, Domain: c.Domain, Config: c, StartedAt: started, FinishedAt: &now,
		Interrupted: true, ReconciliationRequired: held, Warning: "上次预览未保存，没有执行云端写入。"}
	if held {
		r.Warning = dnsReconcile
	}
	return r
}

type dnsOutcomeStore interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// The session lock and exact active-start marker fence the current owner. A
// single PostgreSQL statement either saves BOTH settings and history or neither.
// Keep retention work out of this boundary; never retry an ambiguous response.
const saveDNSOutcomeSQL = `WITH finished AS (
 UPDATE dns_settings SET running=false,requested=CASE WHEN $6::boolean AND requested='sync' THEN '' ELSE requested END,
 report=$1,next_run_at=now()+make_interval(secs=>$2)
 WHERE id AND running AND COALESCE(report->>'active_started_at','')=$5 RETURNING 1
) INSERT INTO dns_sync_runs(started_at,report) SELECT $3,$4 FROM finished`

func saveDNSOutcome(parent context.Context, db dnsOutcomeStore, report dnsReport, retry int, activeStart string) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("编码状态: %w", err)
	}
	history, err := json.Marshal(dnsHistoryReport(report))
	if err != nil {
		return fmt.Errorf("编码历史: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), dnsOutcomeTimeout)
	defer cancel()
	tag, err := db.Exec(ctx, saveDNSOutcomeSQL, string(raw), retry, report.StartedAt, string(history), activeStart, report.ReconciliationRequired)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("执行标记已更换；未覆盖状态或追加历史")
	}
	return nil
}

func (a *app) finishDNSRun(parent context.Context, db dnsOutcomeStore, report dnsReport, retry int, activeStart string) {
	if err := saveDNSOutcome(parent, db, report, retry, activeStart); err != nil {
		ack := 0
		for _, rec := range report.Records {
			if rec.Applied && (rec.Action == "create" || rec.Action == "update" || rec.Action == "delete") {
				ack++
			}
		}
		log.Printf("保存 DNS 任务结果未确认，不自动重放: mode=%s started_at=%s provider_acknowledged_records=%d err=%v",
			report.Mode, report.StartedAt.Format(time.RFC3339Nano), ack, err)
		return
	}
	if report.Mode != "preview" {
		for _, record := range report.Records {
			if record.Name == "url."+report.Domain && record.Action == "hold" && len(record.Current) > 0 && record.Reason == dnsNoReplacement {
				log.Printf("网站 DNS 无健康替代 IP，保留原解析 domain=%s line=%s", record.Name, record.Line)
			}
		}
	}
	// Housekeeping is best effort; a slow prune cannot roll back a saved outcome.
	ctx, cancel := context.WithTimeout(parent, dnsHistoryTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	if _, err := db.Exec(ctx, "DELETE FROM dns_sync_runs WHERE id NOT IN (SELECT id FROM dns_sync_runs ORDER BY id DESC LIMIT 100)"); err != nil {
		log.Printf("DNS 结果已保存；清理旧历史失败: %v", err)
		return
	}
	if _, err := db.Exec(ctx, `UPDATE dns_sync_runs SET report=report-'records'-'candidates'
 WHERE report ?| ARRAY['records','candidates']
 AND id<>COALESCE((SELECT id FROM dns_sync_runs WHERE report->>'mode'='sync'
 AND jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0 ORDER BY id DESC LIMIT 1),-1)`); err != nil {
		log.Printf("DNS 结果已保存；压缩旧历史失败: %v", err)
	}
}

func (a *app) cfWebsiteTargetID(ctx context.Context, websiteURL string) (string, error) {
	if websiteURL == "" {
		return "", nil
	}
	var id string
	err := a.db.QueryRow(ctx, `SELECT COALESCE((SELECT id::text FROM cf_targets WHERE url=$1),'')`, websiteURL).Scan(&id)
	return id, err
}

func (a *app) dnsCandidates(ctx context.Context, c dnsConfig) ([]dnsCandidate, bool, error) {
	return a.dnsCandidatesForPools(ctx, c, true, c.WebsiteEnabled)
}

func (a *app) dnsPoolCandidates(ctx context.Context, c dnsConfig, website bool) ([]dnsCandidate, bool, error) {
	return a.dnsCandidatesForPools(ctx, c, !website, website)
}

func (a *app) dnsCandidatesForPools(ctx context.Context, c dnsConfig, node, website bool) ([]dnsCandidate, bool, error) {
	// Resolve ownership once per snapshot IP, before expanding the node and
	// website pools. No WHOIS/network calls or per-IP database round trips.
	rows, err := a.db.Query(ctx, `WITH resolved AS MATERIALIZED (
 SELECT s.ip,s.is_node,`+dnsProviderColumn+` AS provider,
 CASE WHEN $1::boolean THEN COALESCE((SELECT min((entry->>'delay_ms')::float8)
 FROM jsonb_array_elements(s.checks) entry),0) ELSE 0 END AS delay_ms
 FROM (
 SELECT ip,checks,true AS is_node FROM available_ip_snapshot WHERE $1 OR ($2::boolean AND family(ip)=4)
 UNION ALL
 SELECT cf.ip,NULL,false FROM (VALUES ($3::text)) website(url), LATERAL (`+websiteCFIPsSQL+`) cf
 WHERE $2 AND NOT EXISTS (SELECT 1 FROM available_ip_snapshot a WHERE a.ip=cf.ip)
 ) s `+dnsProviderJoin+`
 WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
) SELECT host(r.ip),r.provider,v.pool,CASE WHEN v.pool='' THEN r.delay_ms ELSE 0 END
 FROM resolved r CROSS JOIN (VALUES (''::text),('cf')) v(pool)
 WHERE (v.pool='' AND $1 AND r.is_node) OR (v.pool='cf' AND $2 AND family(r.ip)=4)
 ORDER BY host(r.ip),v.pool`, node, website, c.WebsiteURL)
	if err != nil {
		return nil, false, err
	}
	items := []dnsCandidate{}
	for rows.Next() {
		item := dnsCandidate{State: "healthy", Reason: "复用已通过的连通性检测结果"}
		if err = rows.Scan(&item.IP, &item.Provider, &item.Pool, &item.Delay); err != nil {
			rows.Close()
			return nil, false, err
		}
		items = append(items, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, false, err
	}
	return items, false, nil
}

func (a *app) dnsLocation(ctx context.Context, ip string) (string, error) {
	ipAddr, err := netip.ParseAddr(ip)
	if err != nil || !publicMetadataPrefix(netip.PrefixFrom(ipAddr, ipAddr.BitLen())) {
		return "", fmt.Errorf("非公网地址")
	}
	location, err := a.resolveIPLocation(ctx, ip)
	if err != nil {
		return "", err
	}
	if location.Status == "conflict" || location.Status == "insufficient" {
		return "", errLocationConflict
	}
	if dnsCountry(location.Country) == "" {
		return "", fmt.Errorf("归属国家或地区未知")
	}
	return location.Country, nil
}

func (a *app) dnsCachedCountries(ctx context.Context, ips []string) (map[string]string, error) {
	rows, err := a.db.Query(ctx, `SELECT s.ip,COALESCE(NULLIF(a.country,''),o.country,l.country,'')
 FROM unnest($1::text[]) s(ip)
 LEFT JOIN available_ip_snapshot a ON a.ip=s.ip::inet
 LEFT JOIN ip_location_overrides o ON o.ip=s.ip::inet
 LEFT JOIN dns_ip_locations l ON l.ip=s.ip::inet AND l.policy_version=$2
 AND l.checked_at>now()-interval '24 hours'
 AND COALESCE(l.location->>'status','') NOT IN ('conflict','insufficient')`, ips, ipLocationPolicyVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	countries := map[string]string{}
	for rows.Next() {
		var ip, country string
		if err := rows.Scan(&ip, &country); err != nil {
			return nil, err
		}
		if dnsCountry(country) != "" {
			countries[ip] = country
		}
	}
	return countries, rows.Err()
}

func (a *app) executeDNS(ctx context.Context, c dnsConfig, report *dnsReport, provider dnsProvider) error {
	return a.executeDNSWithFence(ctx, c, report, provider, nil)
}

func (a *app) executeDNSWithFence(ctx context.Context, c dnsConfig, report *dnsReport, provider dnsProvider, beforeApply func(context.Context) error) error {
	report.Warning = ""
	var err error
	if provider == nil {
		provider, err = newDNSProvider(c.Provider)
		if err != nil {
			return err
		}
	}
	zone, err := provider.Zone(ctx, c.Domain)
	if err != nil {
		return err
	}
	remote, err := provider.Records(ctx, zone)
	if err != nil {
		return err
	}
	candidates, uncertain, err := a.dnsCandidates(ctx, c)
	if err != nil {
		return fmt.Errorf("读取连通性检测结果失败: %w", err)
	}
	report.Candidates = candidates
	publishedFacts, err := a.dnsPublishedFacts(ctx, c, remote)
	if err != nil {
		return fmt.Errorf("读取已发布地址的归属与安全证据失败: %w", err)
	}
	bad := dnsBadAddresses{}
	for ip, fact := range publishedFacts {
		if fact.blacklisted || fact.invalidNodeCert {
			bad[dnsBadIP{false, ip}] = true
		}
		if fact.blacklisted {
			bad[dnsBadIP{true, ip}] = true
		}
	}
	if c.WebsiteEnabled {
		known := map[string]bool{}
		for _, item := range candidates {
			if item.Pool == "cf" {
				known[item.IP] = true
			}
		}
		for _, record := range remote {
			if record.Name != "url."+c.Domain || !dnsManagedPublishedA(c, record) {
				continue
			}
			for _, ip := range record.Values {
				if fact, managed := publishedFacts[ip]; !known[ip] && managed {
					candidates = append(candidates, dnsCandidate{IP: ip, Pool: "cf", State: "healthy", Provider: fact.provider})
					known[ip] = true
				}
			}
		}
	}
	byIP := map[string][]int{}
	for i := range candidates {
		if candidates[i].State != "failed" && candidates[i].State != "pending" {
			byIP[candidates[i].IP] = append(byIP[candidates[i].IP], i)
		}
	}
	ips := make([]string, 0, len(byIP))
	for ip := range byIP {
		ips = append(ips, ip)
	}
	countries, err := a.dnsCachedCountries(ctx, ips)
	if err != nil {
		return fmt.Errorf("读取地区缓存失败: %w", err)
	}
	locationIncomplete := false
	for ip := range byIP {
		if country := countries[ip]; country != "" {
			for _, index := range byIP[ip] {
				candidates[index].Country = country
			}
			continue
		}
		locationIncomplete = true
		for _, index := range byIP[ip] {
			candidates[index].State = "unknown"
			candidates[index].Reason = "等待后台补齐可靠归属地：保留该 IP 已有解析，暂停新增分组"
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = a.filterDNSAvailableNodes(ctx, candidates); err != nil {
		return fmt.Errorf("读取已有节点复查结果失败: %w", err)
	}
	if dnsProviderName(c.Provider) == "huawei" {
		published := map[string][]string{}
		for _, record := range remote {
			country, ok := strings.CutSuffix(record.Name, "."+c.Domain)
			if ok && dnsCountry(country) != "" && record.Type == "A" && record.Status == "ACTIVE" &&
				(record.Line == "default_view" || record.Line == "Dianxin" || record.Line == "Liantong") {
				published[country] = append(published[country], record.Values...)
			}
		}
		if err = a.loadDNSHuaweiNodeHealth(ctx, candidates, published); err != nil {
			return fmt.Errorf("读取华为云线路代理健康结果失败: %w", err)
		}
	}
	if err = a.loadDNSListLatency(ctx, candidates); err != nil {
		return fmt.Errorf("读取可用列表 P95 延迟失败: %w", err)
	}
	if c.WebsiteEnabled {
		if report.WebsiteProbeSummary, err = a.checkDNSWebsite(ctx, c, candidates); err != nil {
			return fmt.Errorf("网站可用性检测失败: %w", err)
		}
	}
	var tierErr error
	if dnsProviderName(c.Provider) == "huawei" {
		tierErr = dnsAdmitHuaweiRoutes(ctx, candidates)
	} else {
		tierErr = dnsAdmitT1(ctx, candidates)
	}
	tierUnavailable := tierErr != nil
	if tierUnavailable {
		report.Warning = "DNS 探针结果查询不完整，缺少准入证据的候选暂停写入"
	}
	if dnsProviderName(c.Provider) == "huawei" {
		dnsSelectHuaweiLatency(candidates)
	} else {
		dnsSelectLatency(candidates)
	}
	if err = a.filterDNSSlowIPs(ctx, candidates); err != nil {
		return fmt.Errorf("读取已有下载测速结果失败: %w", err)
	}
	report.Candidates = candidates
	if dnsProviderName(c.Provider) == "huawei" {
		report.Records = dnsBuildHuaweiPlan(c, candidates, remote, uncertain, bad)
	} else {
		report.Records = dnsBuildPlan(c, candidates, remote, nil, uncertain, bad)
	}
	for _, r := range report.Records {
		if report.Warning == "" && r.Action == "hold" && len(r.Current) > 0 && r.Reason == dnsNoReplacement {
			report.Warning = "部分解析暂无健康替代 IP，已保留原解析，等待恢复或人工核查"
		}
		if report.Warning == "" && r.Action == "hold" && strings.HasPrefix(r.Reason, dnsProtectedRecord) {
			report.Warning = "部分线路保留原解析，具体保护原因见每条线路的记录"
		}
	}
	if uncertain {
		report.Warning = dnsMonitorUnavailable
	} else if locationIncomplete && !tierUnavailable {
		report.Warning = "部分 IP 定位查询不完整：仅保留这些 IP 的已有解析，无健康替代 IP 的记录保留原解析"
	}
	if report.Mode == "preview" {
		return nil
	}
	if err := applyDNSPlan(ctx, c, report, provider, zone, remote, a.db, beforeApply); err != nil {
		return err
	}
	sort.Slice(report.Candidates, func(i, j int) bool { return report.Candidates[i].IP < report.Candidates[j].IP })
	return nil
}

// Providers can implement one Apply with several remote writes. Even a timeout or
// a transport error does not prove that none of them happened.
func applyDNSPlan(ctx context.Context, c dnsConfig, report *dnsReport, provider dnsProvider, zone string, remote []dnsRemoteRecord, db dnsOutcomeStore, beforeApply func(context.Context) error) (err error) {
	attempted := false
	defer func() {
		if attempted && err != nil {
			report.ReconciliationRequired = true
		}
	}()
	var latest []dnsRemoteRecord
	for i := range report.Records {
		r := &report.Records[i]
		if r.Action == "hold" {
			continue
		}
		if r.Action != "unchanged" {
			if latest == nil {
				latest, err = provider.Records(ctx, zone)
				if err != nil {
					return err
				}
				if latest == nil {
					latest = []dnsRemoteRecord{}
				}
			}
			if !dnsSameRemote(remote, latest, r.Name, r.Type, r.Line) {
				r.Action = "hold"
				r.Reason = "云端解析在检查期间发生变化，下轮重新核对"
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if beforeApply != nil {
				if err := beforeApply(ctx); err != nil {
					return err
				}
			}
			attempted = true
			if err = provider.Apply(ctx, zone, *r, c.TTL); err != nil {
				r.Reason = "云端写入结果未确认，可能已部分生效"
				return fmt.Errorf("同步 %s %s 结果未确认：%w", r.Name, r.Type, err)
			}
		}
		r.Applied = true
		if r.Action == "delete" {
			_, err = db.Exec(ctx, "DELETE FROM dns_managed_records WHERE domain=$1 AND name=$2 AND type=$3 AND zone_id=$4", c.Domain, r.Name, r.Type, zone)
		} else {
			_, err = db.Exec(ctx, "INSERT INTO dns_managed_records(domain,name,type,zone_id) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING", c.Domain, r.Name, r.Type, zone)
		}
		if err != nil {
			return fmt.Errorf("本地 DNS 托管状态未确认 (%s %s): %w", r.Name, r.Type, err)
		}
	}
	return nil
}

func (a *app) loadDNSHuaweiNodeHealth(ctx context.Context, items []dnsCandidate, published map[string][]string) error {
	var ips []string
	for _, item := range items {
		if item.Pool != "cf" && item.State == "healthy" {
			ips = append(ips, item.IP)
		}
	}
	if len(ips) == 0 {
		return nil
	}
	rows, err := a.db.Query(ctx, `SELECT host(h.ip),h.status,COALESCE(NULLIF(h.reason,''),'后台代理复查失败') FROM node_ip_health h
 WHERE h.ip=ANY($1::inet[])
 AND h.samples_hash=(SELECT md5(string_agg(config_hash,',' ORDER BY config_hash)) FROM node_proxy_samples)
 AND (h.status='failed' OR (h.status='passed' AND h.checked_at>now()-interval '15 minutes'
 AND h.delay_ms>0 AND h.delay_ms<'Infinity'::float8))`, ips)
	if err != nil {
		return err
	}
	defer rows.Close()
	type proof struct{ status, reason string }
	proofs := map[string]proof{}
	for rows.Next() {
		var ip string
		var p proof
		if err := rows.Scan(&ip, &p.status, &p.reason); err != nil {
			return err
		}
		proofs[ip] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for index := range items {
		item := &items[index]
		if item.Pool == "cf" || item.State != "healthy" {
			continue
		}
		switch p := proofs[item.IP]; p.status {
		case "passed":
			continue
		case "failed":
			item.State, item.Reason = "failed", p.reason
		default:
			item.State, item.Reason = "pending", "缺少近期完整代理复查或代理延迟，暂停发布并等待后台检测"
			if slices.Contains(published[dnsCountry(item.Country)], item.IP) {
				item.State, item.Reason = dnsProxyRechecking, "本地已发布 IP 等待完整代理复查，仅在仍属 T1 且测速达标时保留原线路"
			}
		}
	}
	return nil
}

func (a *app) filterDNSAvailableNodes(ctx context.Context, items []dnsCandidate) error {
	rows, err := a.db.Query(ctx, `SELECT DISTINCT host(p.ip) FROM node_ip_evidence p
 WHERE p.protocol='grpc' AND p.available AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	available := map[string]bool{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return err
		}
		available[ip] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		if items[i].Pool != "cf" && items[i].State == "healthy" && !available[items[i].IP] {
			items[i].State, items[i].Reason = "pending", "已有连通性结果失效，等待可用列表更新后再进入 DNS"
		}
	}
	return nil
}
