package ipguard

import (
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ipguard/backend/internal/websiteprobe"

	"github.com/jackc/pgx/v5"
)

// New agents send heartbeats independently of measurement interval.
const probeOnlineSQL = `COALESCE(enabled AND last_seen>now()-make_interval(secs=>
CASE WHEN heartbeat_at IS NOT NULL THEN 90 ELSE GREATEST(90,interval_seconds*3) END),false)`

// Probe every pool we display so website-only IPs receive the same ongoing
// measurements; shared_node_ip_pool is empty on most deployments, which used to
// leave the available-IP list without any probe latency.
const probeTargetPoolSQL = `SELECT ip FROM shared_node_ip_pool WHERE available AND family(ip)=4 UNION SELECT ip FROM available_node_ip_pool WHERE family(ip)=4 UNION SELECT ip FROM cf_ip_pool WHERE available AND family(ip)=4`

//go:embed probe_result_members.sql
var probeResultMembersSQL string

//go:embed probe_cloud_speed_members.sql
var probeCloudSpeedMembersSQL string

const cloudSpeedProbeInterval = 1800

//go:embed probe_heartbeat.sql
var probeHeartbeatSQL string

// Account for worker batches and the system-ping deadline when aging samples.
const probeSampleWindowSQL = `(interval_seconds + CEIL((SELECT count(*) FROM (` + probeTargetPoolSQL + `) targets)::numeric / concurrency)::integer * (CEIL(timeout_ms::numeric/1000)::integer+2) + 30)`

const refreshPingT1SQL = `SELECT refresh_ping_t1($1,$2,$3::text[]::inet[],$4::text::jsonb)`

func pingTierProbeIDs() (string, string) {
	return strings.ToLower(strings.TrimSpace(env("PING_TIER_PRIMARY_PROBE_ID", ""))),
		strings.ToLower(strings.TrimSpace(env("PING_TIER_SECONDARY_PROBE_ID", "")))
}

// Only the home Unicom probe may be restricted to cloud-speed ping batches.
// The local telecom probe stays a full latency/quality probe because it is the
// sole carrier-quality source after the home probe is retired.
func cloudSpeedProbe(id string) bool {
	unicom, telecom := pingTierProbeIDs()
	return env("PROBE_CLOUD_SPEED_ONLY", "") == "1" && unicom != "" && telecom != "" &&
		unicom != telecom && id == unicom
}

type latencyProbe struct {
	Region              string     `json:"region"`
	Mode                string     `json:"mode"`
	TCPPort             int        `json:"tcp_port"`
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	IntervalSeconds     int        `json:"interval_seconds"`
	TimeoutMS           int        `json:"timeout_ms"`
	Concurrency         int        `json:"concurrency"`
	InterfaceName       string     `json:"interface_name"`
	Enabled             bool       `json:"enabled"`
	LastSeen            *time.Time `json:"last_seen"`
	CreatedAt           time.Time  `json:"created_at"`
	Online              bool       `json:"online"`
	SampleWindowSeconds int        `json:"sample_window_seconds"`
}

type latencyProbeInput struct {
	Region          string `json:"region"`
	Mode            string `json:"mode"`
	TCPPort         int    `json:"tcp_port"`
	Name            string `json:"name"`
	IntervalSeconds int    `json:"interval_seconds"`
	TimeoutMS       int    `json:"timeout_ms"`
	Concurrency     int    `json:"concurrency"`
	InterfaceName   string `json:"interface_name"`
	Enabled         bool   `json:"enabled"`
}

type latencyProbeResult struct {
	ID            int64     `json:"id"`
	IP            string    `json:"ip"`
	DelayMS       float64   `json:"delay_ms"`
	Success       bool      `json:"success"`
	CheckedAt     time.Time `json:"checked_at"`
	BucketSeconds int       `json:"bucket_seconds,omitempty"`
	SampleCount   int64     `json:"sample_count,omitempty"`
	SuccessCount  int64     `json:"success_count,omitempty"`
	DelaySum      float64   `json:"delay_sum,omitempty"`
	MinDelayMS    *float64  `json:"min_delay_ms,omitempty"`
	MaxDelayMS    *float64  `json:"max_delay_ms,omitempty"`
}

type latencyProbeReport struct {
	IP        string    `json:"ip"`
	DelayMS   float64   `json:"delay_ms"`
	Success   bool      `json:"success"`
	CheckedAt time.Time `json:"checked_at"`
}

func newProbeToken() (string, []byte, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(secret)
	digest := sha256.Sum256([]byte(token))
	return token, digest[:], nil
}

func probeTokenHash(token string) []byte {
	digest := sha256.Sum256([]byte(token))
	return digest[:]
}

func validProbeInput(input *latencyProbeInput, create bool) map[string]string {
	fields := map[string]string{}
	if input.Mode == "" {
		input.Mode = "icmp"
	}
	if input.Mode != "icmp" && input.Mode != "tcp" {
		fields["mode"] = "检测模式需为 ICMP 或 TCP"
	}
	if input.TCPPort == 0 {
		input.TCPPort = 443
	}
	if input.TCPPort < 1 || input.TCPPort > 65535 {
		fields["tcp_port"] = "TCP 端口需为 1–65535"
	}
	input.Name = strings.TrimSpace(input.Name)
	input.Region = strings.ToLower(strings.TrimSpace(input.Region))
	if len([]rune(input.Region)) > 80 {
		fields["region"] = "地区长度不能超过 80 个字符"
	}
	input.InterfaceName = strings.TrimSpace(input.InterfaceName)
	if input.Name == "" || len([]rune(input.Name)) > 80 {
		fields["name"] = "名称长度需为 1–80 个字符"
	}
	if input.IntervalSeconds < 15 || input.IntervalSeconds > 86400 {
		fields["interval_seconds"] = "检测间隔需为 15–86400 秒"
	}
	if input.TimeoutMS < 250 || input.TimeoutMS > 10000 {
		fields["timeout_ms"] = "超时需为 250–10000 毫秒"
	}
	if input.Concurrency < 1 || input.Concurrency > 512 {
		fields["concurrency"] = "并发数需为 1–512"
	}
	if len(input.InterfaceName) > 100 {
		fields["interface_name"] = "网卡名称不能超过 100 个字符"
	}
	if create && !input.Enabled {
		input.Enabled = true
	}
	return fields
}

func (a *app) listLatencyProbes(w http.ResponseWriter, r *http.Request) {
	args := []any{r.URL.Query().Get("id"), r.URL.Query().Get("ids"), strings.TrimSpace(r.URL.Query().Get("search"))}
	const filter = ` WHERE ($1='' OR id::text=$1) AND ($2='' OR id::text=ANY(string_to_array($2,','))) AND ($3='' OR name ILIKE '%'||$3||'%')`
	p, ok := a.listPage(w, r, 50, "SELECT count(*) FROM latency_probes"+filter, args...)
	if !ok {
		return
	}
	rows, err := a.db.Query(r.Context(), `SELECT id::text,name,mode,tcp_port,interval_seconds,timeout_ms,concurrency,
interface_name,enabled,last_seen,created_at,region,
`+probeOnlineSQL+` AS online,`+probeSampleWindowSQL+`
FROM latency_probes`+filter+` ORDER BY created_at DESC,id DESC LIMIT $4 OFFSET $5`, append(args, p.Size, p.Offset())...)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	items := []latencyProbe{}
	for rows.Next() {
		var item latencyProbe
		if err = rows.Scan(&item.ID, &item.Name, &item.Mode, &item.TCPPort, &item.IntervalSeconds, &item.TimeoutMS,
			&item.Concurrency, &item.InterfaceName, &item.Enabled, &item.LastSeen,
			&item.CreatedAt, &item.Region, &item.Online, &item.SampleWindowSeconds); err != nil {
			dbError(w, err)
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, items)
}

func (a *app) createLatencyProbe(w http.ResponseWriter, r *http.Request) {
	var input latencyProbeInput
	if !decode(w, r, &input) {
		return
	}
	if fields := validProbeInput(&input, true); len(fields) != 0 {
		apiError(w, http.StatusUnprocessableEntity, "请检查探针配置", fields)
		return
	}
	token, tokenHash, err := newProbeToken()
	if err != nil {
		dbError(w, err)
		return
	}
	encrypted, err := encryptProbeToken(token)
	if err != nil {
		apiError(w, 503, err.Error(), nil)
		return
	}
	var item latencyProbe
	err = a.db.QueryRow(r.Context(), `INSERT INTO latency_probes
(name,token_hash,interval_seconds,timeout_ms,concurrency,interface_name,enabled,token_encrypted,mode,tcp_port,region)
VALUES($1,$2,$3,$4,$5,$6,true,$7,$8,$9,$10)
RETURNING id::text,name,mode,tcp_port,interval_seconds,timeout_ms,concurrency,interface_name,enabled,last_seen,created_at,region,false`,
		input.Name, tokenHash, input.IntervalSeconds, input.TimeoutMS, input.Concurrency, input.InterfaceName, encrypted, input.Mode, input.TCPPort, input.Region).
		Scan(&item.ID, &item.Name, &item.Mode, &item.TCPPort, &item.IntervalSeconds, &item.TimeoutMS, &item.Concurrency,
			&item.InterfaceName, &item.Enabled, &item.LastSeen, &item.CreatedAt, &item.Region, &item.Online)
	if err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusCreated, map[string]any{"probe": item, "token": token})
}

func (a *app) updateLatencyProbe(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if validate.Var(id, "uuid") != nil {
		apiError(w, http.StatusBadRequest, "探针 ID 无效", nil)
		return
	}
	var input latencyProbeInput
	if !decode(w, r, &input) {
		return
	}
	if fields := validProbeInput(&input, false); len(fields) != 0 {
		apiError(w, http.StatusUnprocessableEntity, "请检查探针配置", fields)
		return
	}
	var item latencyProbe
	err := a.db.QueryRow(r.Context(), `UPDATE latency_probes SET name=$2,interval_seconds=$3,
timeout_ms=$4,concurrency=$5,interface_name=$6,enabled=$7,mode=$8,tcp_port=$9,region=$10 WHERE id=$1
RETURNING id::text,name,mode,tcp_port,interval_seconds,timeout_ms,concurrency,interface_name,enabled,last_seen,created_at,region,
`+probeOnlineSQL, id, input.Name,
		input.IntervalSeconds, input.TimeoutMS, input.Concurrency, input.InterfaceName, input.Enabled, input.Mode, input.TCPPort, input.Region).
		Scan(&item.ID, &item.Name, &item.Mode, &item.TCPPort, &item.IntervalSeconds, &item.TimeoutMS, &item.Concurrency,
			&item.InterfaceName, &item.Enabled, &item.LastSeen, &item.CreatedAt, &item.Region, &item.Online)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(w, http.StatusNotFound, "探针不存在", nil)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, item)
}

func (a *app) deleteLatencyProbe(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if validate.Var(id, "uuid") != nil {
		apiError(w, http.StatusBadRequest, "探针 ID 无效", nil)
		return
	}
	result, err := a.db.Exec(r.Context(), "DELETE FROM latency_probes WHERE id=$1", id)
	if err != nil {
		dbError(w, err)
		return
	}
	if result.RowsAffected() == 0 {
		apiError(w, http.StatusNotFound, "探针不存在", nil)
		return
	}
	respond(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *app) rotateLatencyProbeToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if validate.Var(id, "uuid") != nil {
		apiError(w, http.StatusBadRequest, "探针 ID 无效", nil)
		return
	}
	token, tokenHash, err := newProbeToken()
	if err != nil {
		dbError(w, err)
		return
	}
	encrypted, err := encryptProbeToken(token)
	if err != nil {
		apiError(w, 503, err.Error(), nil)
		return
	}
	result, err := a.db.Exec(r.Context(), "UPDATE latency_probes SET token_hash=$2,token_encrypted=$3 WHERE id=$1", id, tokenHash, encrypted)
	if err != nil {
		dbError(w, err)
		return
	}
	if result.RowsAffected() == 0 {
		apiError(w, http.StatusNotFound, "探针不存在", nil)
		return
	}
	respond(w, http.StatusOK, map[string]string{"token": token})
}

func (a *app) latencyProbeHistory(w http.ResponseWriter, r *http.Request) {
	id, ip := r.PathValue("id"), r.URL.Query().Get("ip")
	if validate.Var(id, "uuid") != nil {
		apiError(w, http.StatusBadRequest, "探针 ID 无效", nil)
		return
	}
	canonical, ok := canonicalIP(ip)
	if !ok {
		apiError(w, http.StatusBadRequest, "IP 地址无效", nil)
		return
	}
	hours := 24
	if raw := r.URL.Query().Get("hours"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 24 {
			apiError(w, http.StatusBadRequest, "时间范围需为 1–24 小时", nil)
			return
		}
		hours = parsed
	}
	var exists bool
	if err := a.db.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM latency_probes WHERE id=$1)", id).Scan(&exists); err != nil {
		dbError(w, err)
		return
	}
	if !exists {
		apiError(w, http.StatusNotFound, "探针不存在", nil)
		return
	}
	rows, err := a.db.Query(r.Context(), probeHistorySQL, id, canonical, hours)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	items := []latencyProbeResult{}
	for rows.Next() {
		var item latencyProbeResult
		if err = rows.Scan(&item.ID, &item.IP, &item.DelayMS, &item.Success, &item.CheckedAt, &item.BucketSeconds, &item.SampleCount, &item.SuccessCount, &item.DelaySum, &item.MinDelayMS, &item.MaxDelayMS); err != nil {
			dbError(w, err)
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, items)
}

func (a *app) authorizeLatencyProbe(r *http.Request) (string, bool) {
	value := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(value) < 8 || !strings.EqualFold(value[:7], "Bearer ") {
		return "", false
	}
	token := strings.TrimSpace(value[7:])
	if len(token) < 32 || len(token) > 128 {
		return "", false
	}
	var id string
	err := a.db.QueryRow(r.Context(), `SELECT id::text FROM latency_probes
WHERE token_hash=$1 AND enabled`, probeTokenHash(token)).Scan(&id)
	if err == nil {
		// Recover legacy credentials only after successful hash authentication.
		if encrypted, sealErr := encryptProbeToken(token); sealErr == nil {
			_, _ = a.db.Exec(r.Context(), "UPDATE latency_probes SET token_encrypted=$2 WHERE id=$1 AND token_encrypted IS NULL AND token_hash=$3", id, encrypted, probeTokenHash(token))
		}
	}
	return id, err == nil
}

func (a *app) probeAgentTargets(w http.ResponseWriter, r *http.Request) {
	id, ok := a.authorizeLatencyProbe(r)
	if !ok {
		apiError(w, http.StatusUnauthorized, "探针密钥无效或已停用", nil)
		return
	}
	var interval, timeout, concurrency int
	var interfaceName, mode string
	var port int
	err := a.db.QueryRow(r.Context(), `UPDATE latency_probes SET last_seen=GREATEST(last_seen,now()) WHERE id=$1
RETURNING interval_seconds,timeout_ms,concurrency,interface_name,mode,tcp_port`, id).
		Scan(&interval, &timeout, &concurrency, &interfaceName, &mode, &port)
	if err != nil {
		dbError(w, err)
		return
	}
	if mode == "tcp" && !strings.Contains(r.Header.Get("X-Probe-Features"), "tcp-ping-v1") {
		apiError(w, http.StatusConflict, "当前配置为 TCP Ping，请重新执行一键部署命令升级探针", nil)
		return
	}
	cloudSpeedOnly := cloudSpeedProbe(id)
	pool := probeTargetPoolSQL
	if cloudSpeedOnly {
		if interval != cloudSpeedProbeInterval || mode != "icmp" {
			apiError(w, http.StatusConflict, "Cloud-speed ISP probes require ICMP and interval_seconds=1800", nil)
			return
		}
		pool = probeCloudSpeedMembersSQL
	}
	rows, err := a.db.Query(r.Context(), `SELECT host(p.ip) FROM (`+pool+`) p
WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=p.ip)
AND ($2 OR NOT EXISTS (
 SELECT FROM route_quality q WHERE q.probe_id=$1 AND q.ip=p.ip AND `+qualityVerifiedSQL+`))
GROUP BY p.ip ORDER BY p.ip`, id, cloudSpeedOnly || mode != "icmp")
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	ips := []string{}
	for rows.Next() {
		var ip string
		if err = rows.Scan(&ip); err != nil {
			dbError(w, err)
			return
		}
		ips = append(ips, ip)
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	rows.Close()
	var website *websiteprobe.Task
	// Website evidence is a separate DNS safety check, never a download benchmark.
	if strings.Contains(r.Header.Get("X-Probe-Features"), "website-https-v1") {
		website, err = a.websiteProbeTask(r.Context())
		if err != nil {
			dbError(w, err)
			return
		}
	}
	if website != nil {
		website.Diagnostics = websiteprobe.SupportsDiagnostics(r.Header.Get("X-Probe-Features"))
	}
	respond(w, http.StatusOK, map[string]any{"probe_id": id, "ips": ips, "interval_seconds": interval,
		"timeout_ms": timeout, "concurrency": concurrency, "interface_name": interfaceName,
		"mode": mode, "tcp_port": port, "website": website, "retention_days": 1, "raw_retention_hours": 2, "history_bucket_seconds": 900})
}

func (a *app) reportProbeResults(w http.ResponseWriter, r *http.Request) {
	id, ok := a.authorizeLatencyProbe(r)
	if !ok {
		apiError(w, http.StatusUnauthorized, "探针密钥无效或已停用", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var input struct {
		WebsiteResults []websiteprobe.Result `json:"website_results"`
		Results        []latencyProbeReport  `json:"results"`
		Mode           string                `json:"mode"`
		TCPPort        int                   `json:"tcp_port"`
		BatchID        string                `json:"batch_id"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		apiError(w, http.StatusBadRequest, "上报数据格式错误", nil)
		return
	}
	if len(input.WebsiteResults) > 0 {
		if len(input.Results) != 0 {
			apiError(w, 422, "HTTPS 结果需单独上报", nil)
			return
		}
		a.reportWebsiteProbeResults(w, r, id, input.WebsiteResults, &processWebsiteDiagnostics)
		return
	}
	if len(input.Results) == 0 || len(input.Results) > 10000 {
		apiError(w, http.StatusUnprocessableEntity, "每批需包含 1–10000 条检测结果", nil)
		return
	}
	if input.BatchID != "" && (len(input.BatchID) < 26 || len(input.BatchID) > 32 || strings.Trim(input.BatchID, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "") {
		apiError(w, 422, "批次 ID 无效", nil)
		return
	}
	seen := map[string]struct{}{}
	for i := range input.Results {
		item := &input.Results[i]
		canonical, valid := canonicalIP(item.IP)
		if !valid || math.IsNaN(item.DelayMS) || math.IsInf(item.DelayMS, 0) || item.DelayMS < 0 || item.DelayMS > 60000 {
			apiError(w, http.StatusUnprocessableEntity, "检测结果包含无效 IP 或延迟", nil)
			return
		}
		item.IP = canonical
		if _, duplicate := seen[canonical]; duplicate {
			apiError(w, http.StatusUnprocessableEntity, "一批中不能包含重复 IP", nil)
			return
		}
		seen[canonical] = struct{}{}
		if item.Success && item.DelayMS == 0 {
			item.DelayMS = 0.01
		}
		if input.BatchID != "" && (item.CheckedAt.IsZero() || item.CheckedAt.After(time.Now().Add(2*time.Minute))) {
			apiError(w, 422, "批量上报时间无效", nil)
			return
		}
		if input.BatchID == "" && (item.CheckedAt.IsZero() || item.CheckedAt.After(time.Now().Add(2*time.Minute)) || item.CheckedAt.Before(time.Now().Add(-24*time.Hour))) {
			item.CheckedAt = time.Now().UTC()
		}
	}
	body, err := json.Marshal(input.Results)
	if err != nil {
		apiError(w, http.StatusBadRequest, "上报数据格式错误", nil)
		return
	}
	if input.Mode == "" {
		input.Mode = "icmp"
	}
	if (input.Mode != "icmp" && input.Mode != "tcp") || (input.Mode == "icmp" && input.TCPPort != 0) || (input.Mode == "tcp" && (input.TCPPort < 1 || input.TCPPort > 65535)) {
		apiError(w, 422, "检测模式或端口无效", nil)
		return
	}
	tx, err := a.db.Begin(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	var mode string
	var port, interval int
	err = tx.QueryRow(r.Context(), "SELECT mode,CASE WHEN mode='tcp' THEN tcp_port ELSE 0 END,interval_seconds FROM latency_probes WHERE id=$1 AND enabled FOR NO KEY UPDATE", id).Scan(&mode, &port, &interval)
	if err != nil {
		dbError(w, err)
		return
	}
	if mode != input.Mode || port != input.TCPPort {
		apiError(w, 409, "检测配置已变更，请读取最新任务后重新检测", nil)
		return
	}
	var saved int64
	var savedIPs []string
	unicom, telecom := pingTierProbeIDs()
	trackT1 := mode == "icmp" && unicom != "" && telecom != "" && unicom != telecom && (id == unicom || id == telecom)
	members := probeResultMembersSQL
	if cloudSpeedProbe(id) {
		if mode != "icmp" || interval != cloudSpeedProbeInterval {
			apiError(w, http.StatusConflict, "Cloud-speed ISP probes require ICMP and interval_seconds=1800", nil)
			return
		}
		members = probeCloudSpeedMembersSQL
	}
	err = tx.QueryRow(r.Context(), `WITH received AS MATERIALIZED (
SELECT r.ip::inet AS ip,r.delay_ms,r.success,r.checked_at
FROM jsonb_to_recordset($2::jsonb) AS r(ip text,delay_ms double precision,success boolean,checked_at timestamptz)
), target_ips AS MATERIALIZED (`+members+`), claimed AS (
INSERT INTO latency_probe_batches(probe_id,batch_id) SELECT $1,$5::text WHERE $5<>''
ON CONFLICT DO NOTHING RETURNING 1
), inserted AS (
INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at,mode,tcp_port)
SELECT $1,p.ip,p.delay_ms,p.success,p.checked_at,$3,$4 FROM received p
JOIN target_ips pool ON pool.ip=p.ip
WHERE $5='' OR (p.checked_at>=now()-interval '24 hours' AND EXISTS(SELECT 1 FROM claimed))
RETURNING ip
), seen AS (
UPDATE latency_probes SET last_seen=GREATEST(last_seen,now()) WHERE id=$1 RETURNING id
)
SELECT count(*),array_agg(host(ip)) FILTER (WHERE $6::bool) FROM inserted`, id, string(body), input.Mode, input.TCPPort, input.BatchID, trackT1).Scan(&saved, &savedIPs)
	if err != nil {
		dbError(w, err)
		return
	}
	if len(savedIPs) > 0 {
		if _, err = tx.Exec(r.Context(), refreshPingT1SQL, unicom, telecom, savedIPs, pingUSRegions); err != nil {
			dbError(w, err)
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]int64{"saved": saved})
}

func (a *app) probeAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	id, ok := a.authorizeLatencyProbe(r)
	if !ok {
		apiError(w, http.StatusUnauthorized, "探针密钥无效或已停用", nil)
		return
	}
	if _, err := a.db.Exec(r.Context(), probeHeartbeatSQL, id); err != nil {
		dbError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]bool{"ok": true})
}
