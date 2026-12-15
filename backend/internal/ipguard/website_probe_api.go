package ipguard

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"ipguard/backend/internal/websiteprobe"
)

const websiteProbeDNSIPsSQL = `SELECT address.value::inet AS ip FROM dns_settings,
 jsonb_array_elements(COALESCE(report->'records','[]'::jsonb)) record,
 jsonb_array_elements_text(COALESCE(record->'current','[]'::jsonb)||COALESCE(record->'desired','[]'::jsonb)) address
 WHERE record->>'name'='url.'||(config->>'domain') AND record->>'type'='A'`

const websiteCFIPsSQL = `SELECT r.ip FROM cf_targets t JOIN cf_results r ON r.target_id=t.id
 JOIN cf_ip_pool p ON p.ip=r.ip WHERE t.url=website.url AND r.available AND p.available
 AND family(r.ip)=4 AND masklen(r.ip)=32`

const websiteProbeIPsSQL = `SELECT ip FROM available_ip_snapshot WHERE family(ip)=4 UNION ` + websiteProbeDNSIPsSQL + ` UNION ` + websiteCFIPsSQL

// A website batch is all-or-nothing. Check normal /32s as a set, then stop at
// the first host outside DNS, CF and the snapshot. The feed uses host(ip):
// check up to 32 legacy mask variants only for an otherwise missing host.
// Blacklist against the original inet; preserve errors for malformed DNS data.
const websiteProbeResultMembersSQL = `WITH website(url) AS (VALUES ($2::text)), dns_ips AS MATERIALIZED (` + websiteProbeDNSIPsSQL + `),
published AS MATERIALIZED (
 SELECT host(d.ip) AS ip FROM dns_ips d WHERE NOT EXISTS (SELECT 1 FROM ip_blacklist b WHERE b.ip=d.ip)
), exact AS MATERIALIZED (
 SELECT s.ip FROM available_ip_snapshot s WHERE s.ip=ANY($1::text[]::inet[])
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 UNION ALL SELECT s.ip FROM website, LATERAL (` + websiteCFIPsSQL + `) s
 WHERE s.ip=ANY($1::text[]::inet[]) AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
), unresolved AS MATERIALIZED (
 SELECT r.ip FROM unnest($1::text[]::inet[]) r(ip)
 WHERE NOT EXISTS(SELECT 1 FROM exact e WHERE e.ip=r.ip)
 AND NOT EXISTS(SELECT 1 FROM published p WHERE p.ip=host(r.ip))
)
SELECT CASE WHEN EXISTS(SELECT 1 FROM published WHERE ip IS NULL) THEN NULL::boolean
ELSE NOT EXISTS (
 SELECT 1 FROM unresolved r WHERE NOT EXISTS (
  SELECT 1 FROM available_ip_snapshot s
  WHERE s.ip=ANY(ARRAY(SELECT set_masklen(r.ip,bits) FROM generate_series(0,31) bits))
  AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip) OFFSET 0
 )
) END`

func (a *app) websiteProbeTask(ctx context.Context) (*websiteprobe.Task, error) {
	c, err := a.loadDNSConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !c.WebsiteEnabled || c.WebsiteURL == "" {
		return nil, nil
	}
	ips, err := a.websiteProbeIPs(ctx, c.WebsiteURL)
	if err != nil {
		return nil, err
	}
	task := &websiteprobe.Task{URL: c.WebsiteURL, IPs: ips}
	if c.WebsiteURL == "https://status.icu.im/" || c.WebsiteURL == "https://status.icu.im" {
		task.ExpectedText = "<title>利姆萨·罗敏萨</title>"
	}
	return task, nil
}

func (a *app) websiteProbeIPs(ctx context.Context, target string) ([]string, error) {
	rows, err := a.db.Query(ctx, `SELECT host(ip) FROM (VALUES ($1::text)) website(url), LATERAL (`+websiteProbeIPsSQL+`) targets
 WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=targets.ip) ORDER BY ip`, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ips := []string{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		addr, err := netip.ParseAddr(ip)
		if err == nil && publicMetadataPrefix(netip.PrefixFrom(addr, addr.BitLen())) {
			ips = append(ips, ip)
		}
	}
	return ips, rows.Err()
}

func (a *app) websiteProbeResultMembers(ctx context.Context, target string, items []websiteprobe.Result) (bool, error) {
	seen := make(map[string]struct{}, len(items))
	ips := make([]string, 0, len(items))
	allPublic := true
	for _, item := range items {
		if _, known := seen[item.IP]; known {
			continue
		}
		seen[item.IP] = struct{}{}
		// The original whitelist compared exact strings from host(ip). Never
		// normalize invalid input into an accepted member or cast it in SQL.
		addr, err := netip.ParseAddr(item.IP)
		if err != nil || !publicMetadataPrefix(netip.PrefixFrom(addr, addr.BitLen())) || addr.String() != item.IP {
			allPublic = false
			continue
		}
		ips = append(ips, item.IP)
	}
	// A configuration/database error still precedes an invalid report.
	var members bool
	err := a.db.QueryRow(ctx, websiteProbeResultMembersSQL, ips, target).Scan(&members)
	return allPublic && members, err
}

func (a *app) reportWebsiteProbeResults(w http.ResponseWriter, r *http.Request, id string, items []websiteprobe.Result, diagnostics *websiteDiagnosticLog) {
	if len(items) > 10000 {
		apiError(w, 422, "每批最多 10000 条 HTTPS 结果", nil)
		return
	}
	c, err := a.loadDNSConfig(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	if !c.WebsiteEnabled || c.WebsiteURL == "" {
		apiError(w, 409, "网站检测已停用", nil)
		return
	}
	allowed, err := a.websiteProbeResultMembers(r.Context(), c.WebsiteURL, items)
	if err != nil {
		dbError(w, err)
		return
	}
	seen := map[string]bool{}
	for _, item := range items {
		validKind := item.ErrorKind == "certificate" || item.ErrorKind == "timeout" || item.ErrorKind == "connection" || item.ErrorKind == "http"
		validOutcome := (!item.Success && validKind) || (item.Success && item.ErrorKind == "" && item.HTTPStatus >= 200 && item.HTTPStatus < 400)
		if item.URL != c.WebsiteURL || !allowed || seen[item.IP] || !validOutcome || item.HTTPStatus < 0 || item.HTTPStatus > 599 || math.IsNaN(item.DelayMS) || math.IsInf(item.DelayMS, 0) || item.DelayMS < 0 || item.DelayMS > 60000 || item.CheckedAt.After(time.Now().Add(5*time.Second)) || item.CheckedAt.Before(time.Now().Add(-10*time.Minute)) {
			apiError(w, 422, "HTTPS 结果包含无效目标、状态、时间或延迟", nil)
			return
		}
		seen[item.IP] = true
	}
	body, err := json.Marshal(items)
	if err != nil {
		dbError(w, err)
		return
	}
	err = a.saveWebsiteReport(r.Context(), id, string(body))
	if err != nil {
		dbError(w, err)
		return
	}
	diagnostics.record(items, r.Header.Get(websiteprobe.DiagnosticsHeader))
	respond(w, 200, map[string]int{"saved": len(items)})
}

type websiteWrite struct {
	ctx      context.Context
	id, body string
	done     chan error
}

type websiteWriteQueue struct {
	mu      sync.Mutex
	writer  sync.Mutex
	pending []websiteWrite
}

// Collect overlapping reports without holding a connection during the wait.
func (a *app) saveWebsiteReport(ctx context.Context, id, body string) error {
	q := &a.websiteWrites
	report := websiteWrite{ctx, id, body, make(chan error, 1)}
	q.mu.Lock()
	if len(q.pending) >= 8 {
		q.mu.Unlock()
		return a.insertWebsiteReports(ctx, []string{id}, []string{body})
	}
	leader := len(q.pending) == 0
	q.pending = append(q.pending, report)
	q.mu.Unlock()
	if leader {
		time.Sleep(200 * time.Millisecond)
		q.writer.Lock()
		q.mu.Lock()
		pending := q.pending
		q.pending = nil
		q.mu.Unlock()
		a.flushWebsiteReports(pending)
		q.writer.Unlock()
	}
	select {
	case err := <-report.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *app) flushWebsiteReports(pending []websiteWrite) {
	var ids, bodies []string
	active := pending[:0]
	for _, report := range pending {
		if err := report.ctx.Err(); err != nil {
			report.done <- err
			continue
		}
		active = append(active, report)
		ids = append(ids, report.id)
		bodies = append(bodies, report.body)
	}
	if len(active) == 0 {
		return
	}
	// A disconnected caller must not cancel another probe's commit.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := a.insertWebsiteReports(ctx, ids, bodies)
	var pgErr *pgconn.PgError
	// A probe may have been removed after authentication. Isolate constraint failures.
	retry := len(active) > 1 && errors.As(err, &pgErr) && pgErr.Code == "23503"
	for _, report := range active {
		if retry {
			report.done <- a.insertWebsiteReports(report.ctx, []string{report.id}, []string{report.body})
		} else {
			report.done <- err
		}
	}
}

func (a *app) insertWebsiteReports(ctx context.Context, ids, bodies []string) error {
	_, err := a.db.Exec(ctx, `INSERT INTO website_probe_results(probe_id,ip,target_url,success,delay_ms,http_status,error_kind,checked_at)
 SELECT b.id::uuid,r.ip::inet,r.url,r.success,r.delay_ms,r.http_status,r.error_kind,r.checked_at
 FROM unnest($1::text[],$2::text[]) b(id,body)
 CROSS JOIN LATERAL jsonb_to_recordset(b.body::jsonb) r(ip text,url text,success boolean,delay_ms float8,http_status integer,error_kind text,checked_at timestamptz)
 ON CONFLICT DO NOTHING`, ids, bodies)
	return err
}
