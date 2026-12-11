package ipguard

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/netip"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

const websiteProbeIPsSQL = `SELECT ip FROM available_ip_snapshot WHERE family(ip)=4
 UNION SELECT address.value::inet FROM dns_settings,
 jsonb_array_elements(COALESCE(report->'records','[]'::jsonb)) record,
 jsonb_array_elements_text(COALESCE(record->'current','[]'::jsonb)||COALESCE(record->'desired','[]'::jsonb)) address
 WHERE record->>'name'='url.'||(config->>'domain') AND record->>'type'='A'`

func (a *app) websiteProbeTask(ctx context.Context) (*websiteprobe.Task, error) {
	c, err := a.loadDNSConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !c.WebsiteEnabled || c.WebsiteURL == "" {
		return nil, nil
	}
	ips, err := a.websiteProbeIPs(ctx)
	if err != nil {
		return nil, err
	}
	return &websiteprobe.Task{URL: c.WebsiteURL, IPs: ips}, nil
}

func (a *app) websiteProbeIPs(ctx context.Context) ([]string, error) {
	rows, err := a.db.Query(ctx, `SELECT host(ip) FROM (`+websiteProbeIPsSQL+`) targets
 WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=targets.ip) ORDER BY ip`)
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

func (a *app) reportWebsiteProbeResults(w http.ResponseWriter, r *http.Request, id string, items []websiteprobe.Result, diagnostics *websiteDiagnosticLog) {
	if len(items) > 10000 {
		apiError(w, 422, "每批最多 10000 条 HTTPS 结果", nil)
		return
	}
	task, err := a.websiteProbeTask(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	if task == nil {
		apiError(w, 409, "网站检测已停用", nil)
		return
	}
	allowed := map[string]bool{}
	for _, ip := range task.IPs {
		allowed[ip] = true
	}
	seen := map[string]bool{}
	for _, item := range items {
		validKind := item.ErrorKind == "certificate" || item.ErrorKind == "timeout" || item.ErrorKind == "connection" || item.ErrorKind == "http"
		validOutcome := (!item.Success && validKind) || (item.Success && item.ErrorKind == "" && item.HTTPStatus >= 200 && item.HTTPStatus < 400)
		if item.URL != task.URL || !allowed[item.IP] || seen[item.IP] || !validOutcome || item.HTTPStatus < 0 || item.HTTPStatus > 599 || math.IsNaN(item.DelayMS) || math.IsInf(item.DelayMS, 0) || item.DelayMS < 0 || item.DelayMS > 60000 || item.CheckedAt.After(time.Now().Add(5*time.Second)) || item.CheckedAt.Before(time.Now().Add(-10*time.Minute)) {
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
	_, err = a.db.Exec(r.Context(), `INSERT INTO website_probe_results(probe_id,ip,target_url,success,delay_ms,http_status,error_kind,checked_at)
 SELECT $1,r.ip::inet,r.url,r.success,r.delay_ms,r.http_status,r.error_kind,r.checked_at
 FROM jsonb_to_recordset($2::jsonb) r(ip text,url text,success boolean,delay_ms float8,http_status integer,error_kind text,checked_at timestamptz)
 ON CONFLICT DO NOTHING`, id, string(body))
	if err != nil {
		dbError(w, err)
		return
	}
	diagnostics.record(items, r.Header.Get(websiteprobe.DiagnosticsHeader))
	respond(w, 200, map[string]int{"saved": len(items)})
}
