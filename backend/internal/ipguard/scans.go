package ipguard

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"iter"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const defaultNodeScanConcurrency = 300

// Shared across protocol jobs so concurrent scans cannot double Xray memory use.
var xrayScanSlots = make(chan struct{}, defaultNodeScanConcurrency)
var singBoxScanSlots = make(chan struct{}, 12)

func acquireXrayScanSlot(ctx context.Context) bool {
	return acquireScanSlot(ctx, xrayScanSlots)
}

func acquireScanSlot(ctx context.Context, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

const scanLock = "ipfilter:scan:active"
const scanTTL = 24 * time.Hour
const scanHeartbeat = 10 * time.Second
const asnScanProgressInterval = 5 * time.Second

// Renew the lease and check cancellation in one Redis round trip.
const scanControlScript = `
if redis.call('get',KEYS[1]) ~= ARGV[1] then return -1 end
redis.call('expire',KEYS[1],45)
return redis.call('exists',unpack(KEYS,2))`

type scanInput struct {
	Incremental     bool     `json:"incremental"`
	NodeID          string   `json:"node_id"`
	NetworkIDs      []string `json:"network_ids,omitempty"`
	CIDRs           []string `json:"cidrs,omitempty"`
	URL             string   `json:"url"`
	Timeout         int      `json:"timeout_ms"`
	Concurrency     int      `json:"concurrency"`
	IntervalMinutes int      `json:"interval_minutes"`
	FullEvery       int      `json:"full_every"`
	// ASN 地区后台任务附带来源信息，供检测记录区分普通网段任务。
	Source    string `json:"source,omitempty"`
	ASNID     string `json:"asn_id,omitempty"`
	ASNNumber int64  `json:"asn_number,omitempty"`
	Country   string `json:"country,omitempty"`
	// 后台 ASN 批次先做 ICMP 预筛，减少无效的代理连接尝试。
	PingFirst   bool `json:"ping_first,omitempty"`
	PingChecked int  `json:"ping_checked,omitempty"`
	PingPassed  int  `json:"ping_passed,omitempty"`
	PingSkipped int  `json:"ping_skipped,omitempty"`
}
type scanResult struct {
	Certificate   *certificateCheck `json:"certificate,omitempty"`
	HTTPStatus    int               `json:"http_status,omitempty"`
	IP            string            `json:"ip"`
	Status        string            `json:"status"`
	Delay         int               `json:"delay_ms"`
	Error         string            `json:"error,omitempty"`
	Change        string            `json:"change,omitempty"`
	PreviousDelay *int              `json:"previous_delay_ms,omitempty"`
}
type scanJob struct {
	LeaseID    string       `json:"-"`
	TargetID   string       `json:"target_id,omitempty"`
	Protocol   string       `json:"protocol,omitempty"`
	ConfigHash string       `json:"-"`
	Queued     bool         `json:"queued,omitempty"`
	ID         string       `json:"id"`
	Input      scanInput    `json:"input"`
	Round      int          `json:"round"`
	Scope      string       `json:"scope"`
	NextRunAt  *time.Time   `json:"next_run_at,omitempty"`
	StartedAt  time.Time    `json:"started_at"`
	FinishedAt *time.Time   `json:"finished_at,omitempty"`
	UserID     string       `json:"user_id"`
	NodeName   string       `json:"node_name"`
	URL        string       `json:"url"`
	CIDRs      []string     `json:"cidrs"`
	Status     string       `json:"status"`
	Total      int          `json:"total"`
	Completed  int          `json:"completed"`
	Success    int          `json:"success"`
	Results    []scanResult `json:"results"`
	Error      string       `json:"error,omitempty"`
	UpdatedAt  time.Time    `json:"updated_at"`
}

func (j scanJob) leaseID() string {
	if j.LeaseID != "" {
		return j.LeaseID
	}
	return j.ID
}

func scanKey(id string) string       { return "ipfilter:scan:job:" + id }
func latestKey(userID string) string { return "ipfilter:scan:latest:" + userID }

func (a *app) startScan(w http.ResponseWriter, r *http.Request) {
	var input scanInput
	if !decode(w, r, &input) {
		return
	}
	if validate.Var(input.NodeID, "uuid") != nil || len(input.NetworkIDs) == 0 || len(input.NetworkIDs) > 64 {
		apiError(w, 422, "请选择节点和 1–64 个网段", nil)
		return
	}
	for _, id := range input.NetworkIDs {
		if validate.Var(id, "uuid") != nil {
			apiError(w, 422, "网段 ID 无效", nil)
			return
		}
	}
	if input.Incremental && input.IntervalMinutes != 0 {
		apiError(w, 422, "增量检测请使用单次检测；自动巡检请使用全量检测", nil)
		return
	}
	if input.IntervalMinutes != 0 && (input.IntervalMinutes < 1 || input.IntervalMinutes > 1440 || input.FullEvery < 1 || input.FullEvery > 288) {
		apiError(w, 422, "巡检间隔为 1–1440 分钟，全量扫描频率为 1–288 轮", nil)
		return
	}
	if input.Timeout < 1000 || input.Timeout > 15000 {
		apiError(w, 422, "超时范围 1000–15000 毫秒", nil)
		return
	}
	target, err := url.Parse(input.URL)
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") || target.User != nil || target.Fragment != "" || len(input.URL) > 2048 {
		apiError(w, 422, "检测网址需为有效的 HTTP/HTTPS 地址，不含账号和片段", nil)
		return
	}
	var raw, name string
	err = a.db.QueryRow(r.Context(), "SELECT share_uri,name FROM nodes WHERE id=$1 AND enabled=true", input.NodeID).Scan(&raw, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(w, 422, "节点不存在或已停用", nil)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	template, _, err := parseShare(raw)
	if err != nil {
		apiError(w, 422, "请先为该节点添加有效的 VLESS / Trojan 链接", nil)
		return
	}
	protocol := nodeConnectivityProtocol(raw)
	if protocol == "" {
		apiError(w, 422, "连通性检测仅使用 gRPC 节点，结果供所有协议共用", nil)
		return
	}
	rows, err := a.db.Query(r.Context(), `SELECT w.id::text,w.cidr::text FROM networks w WHERE w.id=ANY($1::uuid[]) AND w.enabled
 AND NOT EXISTS(SELECT 1 FROM protocol_networks p WHERE p.network_id=w.id AND p.cidr=w.cidr AND p.protocol=$2)`, input.NetworkIDs, protocol)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	cidrs := []string{}
	for rows.Next() {
		var id, cidr string
		if err = rows.Scan(&id, &cidr); err != nil {
			dbError(w, err)
			return
		}
		cidrs = append(cidrs, cidr)
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	if len(cidrs) == 0 {
		apiError(w, 422, "所选网段在当前协议池中均已禁用或删除，请恢复网段后重试", nil)
		return
	}
	job, status, message := a.launchNodeScan(r.Context(), r.Context().Value(userContextKey{}).(user).ID, input, raw, name, template, cidrs, false)
	if message != "" {
		apiError(w, status, message, nil)
		return
	}
	respond(w, status, job)
}

// Rechecks share the normal task lease and persistence, but keep existing patrol schedules.
func (a *app) launchNodeScan(ctx context.Context, userID string, input scanInput, raw, name string, template map[string]any, cidrs []string, keepSchedule bool) (scanJob, int, string) {
	protocol := nodeConnectivityProtocol(raw)
	if protocol == "" {
		return scanJob{}, 422, "连通性检测仅使用 gRPC 节点"
	}
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return scanJob{}, 500, "无法创建任务"
	}
	id := hex.EncodeToString(bytes)
	locked, err := a.redis.SetNX(ctx, scanLock+":"+protocol, id, 45*time.Second).Result()
	if err != nil {
		return scanJob{}, 503, "任务服务暂时不可用"
	}
	if !locked {
		return scanJob{}, 409, "已有测试正在运行，请等待完成或停止当前任务"
	}
	input.Concurrency = defaultNodeScanConcurrency
	job := scanJob{Input: input, Round: 1, Scope: "full", StartedAt: time.Now().UTC(), ID: id, UserID: userID, NodeName: name, URL: input.URL, CIDRs: cidrs, Status: "running", Results: []scanResult{}}
	if input.Incremental {
		job.Scope = "incremental"
	}
	job.Protocol = protocol
	// Configuration identity only, not a security hash. PostgreSQL compares md5(share_uri).
	fingerprint := md5.Sum([]byte(raw))
	job.ConfigHash = hex.EncodeToString(fingerprint[:])
	if err = a.persistScan(ctx, &job); err == nil {
		err = a.redis.Set(ctx, latestKey(job.UserID), id, scanTTL).Err()
	}
	if err != nil {
		a.releaseLock(job.lockKey(), id)
		a.discardScanRecord(ctx, job.ID)
		return scanJob{}, 503, "任务保存失败，请重试"
	}
	if input.IntervalMinutes > 0 {
		data, _ := json.Marshal(job)
		if _, err = a.db.Exec(ctx, `INSERT INTO node_scan_schedules(protocol,job_id,job) VALUES($1,$2,$3)
   ON CONFLICT(protocol) DO UPDATE SET job_id=excluded.job_id,job=excluded.job,enabled=true,updated_at=now()`, job.Protocol, job.ID, data); err != nil {
			a.releaseLock(job.lockKey(), id)
			a.discardScanRecord(ctx, job.ID)
			return scanJob{}, 500, "任务保存失败，请重试"
		}
	} else if !keepSchedule {
		if _, err = a.db.Exec(ctx, "UPDATE node_scan_schedules SET enabled=false,updated_at=now() WHERE protocol=$1", job.Protocol); err != nil {
			a.releaseLock(job.lockKey(), id)
			a.discardScanRecord(ctx, job.ID)
			return scanJob{}, 500, "任务保存失败，请重试"
		}
	}
	if engineLocal || a.db == nil {
		go a.runScan(job, template)
	} else if err = a.enqueueEngineJob(ctx, job.ID, "node_scan"); err != nil {
		a.releaseLock(job.lockKey(), id)
		a.discardScanRecord(ctx, job.ID)
		return scanJob{}, 503, "任务队列暂时不可用，请稍后重试"
	}
	return job, 202, ""
}
func (a *app) persistScan(ctx context.Context, job *scanJob) error {
	job.UpdatedAt = time.Now().UTC()
	if err := a.persistScanDatabase(ctx, job); err != nil {
		return err
	}
	return a.persistScanRedis(ctx, job)
}

// The database stores durable round history; keep these writes independent of
// the live Redis snapshot so a slow history write cannot interrupt probing.
func (a *app) persistScanDatabase(ctx context.Context, job *scanJob) error {
	return a.persistScanState(ctx, job, false)
}

func (a *app) persistScanState(ctx context.Context, job *scanJob, recordSaved bool) error {
	if job.TargetID != "" {
		return nil
	}
	if a.db != nil && job.Input.IntervalMinutes > 0 && job.Protocol != "" {
		// An explicit stop disables the schedule; shutdown/interruption keeps it resumable.
		schedule := *job
		schedule.Results = nil
		data, err := json.Marshal(schedule)
		if err != nil {
			return err
		}
		if _, err = a.db.Exec(ctx, `UPDATE node_scan_schedules SET job=$2,enabled=enabled AND $3,updated_at=now() WHERE protocol=$1 AND job_id=$4`, job.Protocol, data, job.Status != "cancelled", job.ID); err != nil {
			return err
		}
	}
	if !recordSaved {
		if err := a.saveScanRecord(ctx, job, nil); err != nil {
			return err
		}
	}
	if a.db != nil && job.Input.Source == "asn_region" && job.Scope == "full" && job.Status == "completed" && job.Completed == job.Total && job.FinishedAt != nil && len(job.CIDRs) == 1 {
		_, err := a.db.Exec(ctx, `UPDATE asn_region_scan_chunks
 SET last_scan_at=CASE WHEN $4 THEN last_scan_at ELSE $2 END,
  last_ping_skip_at=CASE WHEN $4 THEN $2 ELSE NULL END,
  last_job_id=CASE WHEN $4 THEN last_job_id ELSE $3 END
 WHERE cidr=$1::text::cidr AND COALESCE(GREATEST(last_scan_at,last_ping_skip_at),'-infinity')<$2`,
			job.CIDRs[0], job.FinishedAt, job.ID, job.Input.PingSkipped > 0)
		return err
	}
	return nil
}

func (a *app) persistScanRedis(ctx context.Context, job *scanJob) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = a.redis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Set(ctx, scanKey(job.ID), data, scanTTL)
		// A queued job must not replace the currently running job in the
		// "latest" slot until it actually owns the protocol lease.
		if !job.Queued || job.Status == "running" || job.Status == "completed" {
			if job.TargetID != "" {
				// Long-running CF tasks must remain discoverable beyond the snapshot TTL.
				pipe.Set(ctx, cfLatestKey, job.ID, scanTTL)
			} else {
				pipe.Set(ctx, latestKey(job.UserID), job.ID, scanTTL)
			}
			if job.Protocol != "" && job.TargetID == "" {
				pipe.Set(ctx, latestKey(job.UserID)+":"+job.Protocol, job.ID, scanTTL)
			}
		}
		return nil
	})
	return err
}
func (a *app) releaseLock(key, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = a.redis.Eval(ctx, `if redis.call('get',KEYS[1])==ARGV[1] then return redis.call('del',KEYS[1]) end return 0`, []string{key}, id).Err()
}
func (a *app) runScanTargets(parent context.Context, job scanJob, input scanInput, template map[string]any, total int, targets iter.Seq[netip.Addr], previous map[string]scanResult) scanJob {
	defer func() {
		pool := job.Protocol
		if job.TargetID != "" {
			pool = "cf"
		}
		log.Printf("扫描完成 job=%s pool=%s ranges=%s total=%d success=%d status=%s elapsed=%s", job.ID, pool, strings.Join(job.CIDRs, ","), job.Total, job.Success, job.Status, time.Since(job.StartedAt).Round(time.Second))
	}()
	ctx, cancel := scanRoundContext(parent)
	defer cancel()
	workerCount := min(input.Concurrency, total)
	var processSlots chan struct{}
	if job.TargetID == "" {
		if _, err := exec.LookPath(proxyKernelBinary(template)); err != nil {
			a.persistQueuedFinal(&job, "interrupted", "Proxy core is not executable; existing IP evidence was not updated")
			return job
		}
		processSlots = singBoxScanSlots
		if template["network"] == "xhttp" || env("PROBE_KERNEL", "sing-box") == "xray" {
			processSlots = xrayScanSlots
		}
	}
	if processSlots != nil {
		workerCount = min(workerCount, cap(processSlots))
	}
	work := make(chan netip.Addr, workerCount)
	// Bound queue allocation even when a CF job spans a large address range.
	results := make(chan scanResult, min(total, 4096))
	job.Results = make([]scanResult, 0, min(total, 4096))
	var workers sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for ip := range work {
				if ctx.Err() != nil {
					return
				}
				// Wait before starting the per-IP deadline; other protocol jobs share slots.
				if processSlots != nil && !acquireScanSlot(ctx, processSlots) {
					return
				}
				probeCtx, stop := context.WithTimeout(ctx, time.Duration(input.Timeout)*time.Millisecond)
				var delay, code int
				var err error
				var certificate *certificateCheck
				if job.TargetID != "" {
					started := time.Now()
					code, err = probeCF(probeCtx, ip, input.URL, nil)
					delay = max(1, int(time.Since(started).Milliseconds()))
				} else {
					delay, err = probeIP(probeCtx, template, ip, input.URL)
					if err == nil {
						serverName, _ := template["servername"].(string)
						status := "not_required"
						if template["tls"] == true {
							status = "passed"
						}
						certificate = &certificateCheck{Status: status, ServerName: serverName, CheckedAt: time.Now().UTC()}
					}
				}
				stop()
				if processSlots != nil {
					<-processSlots
				}
				if ctx.Err() != nil {
					return
				}
				result := scanResult{IP: ip.String(), Status: "success", Delay: delay, HTTPStatus: code, Certificate: certificate}
				if err != nil {
					if env("PROBE_DEBUG", "") == "1" {
						// Keep test URL query parameters out of diagnostic logs.
						detail := strings.ReplaceAll(err.Error(), input.URL, "[test-url]")
						log.Printf("probe failed job=%s protocol=%s ip=%s error=%q", job.ID, job.Protocol, ip, detail)
					}
					result.Status = "failed"
					result.Error = probeError(err)
					if errors.Is(err, errGRPCTransportForbidden) {
						result.Status = "inconclusive"
						result.Error = "gRPC 传输返回 403，无法判定 IP 是否可用"
					}
					if job.TargetID != "" {
						result.Error = "HTTPS 请求失败或超时"
						if code >= 400 {
							result.Error = "网站返回 HTTP 错误状态"
						}
					}
				}
				select {
				case results <- result:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(work)
		for ip := range targets {
			select {
			case work <- ip:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { workers.Wait(); close(results) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	publishedCompleted := job.Completed
	asnRound := job.Input.Source == "asn_region"
	var lastRedisAttempt time.Time
	lastDatabaseAttempt := job.UpdatedAt
	var heartbeat sync.WaitGroup
	done := ctx.Done()
	for {
		select {
		case result, ok := <-results:
			if !ok {
				// A running snapshot must never overwrite the final state.
				heartbeat.Wait()
				if job.Status == "running" {
					if ctx.Err() != nil {
						job.Status = "interrupted"
						job.Error = scanRoundInterruptedMessage()
					} else {
						job.Status = "completed"
					}
				}
				finalCtx, stop := context.WithTimeout(context.Background(), 30*time.Second)
				defer stop()
				finished := time.Now().UTC()
				job.FinishedAt = &finished
				saveErr := a.saveScanResults(finalCtx, job)
				if saveErr != nil {
					job.Status = "interrupted"
					job.Error = "可用 IP 列表保存失败，请重新测试"
				}
				if input.IntervalMinutes > 0 && job.Status == "completed" {
					return job
				}
				job.UpdatedAt = time.Now().UTC()
				err := a.persistScanState(finalCtx, &job, saveErr == nil)
				if err == nil {
					err = a.persistScanRedis(finalCtx, &job)
				}
				if err != nil {
					job.Status = "interrupted"
					job.Error = "结果保存失败，请重新测试"
				}
				return job
			}
			result = compareResult(result, previous)
			job.Results = append(job.Results, result)
			job.Completed++
			if result.Status == "success" {
				job.Success++
			}
		case <-done:
			if job.Status == "running" {
				job.Status = "interrupted"
				job.Error = scanRoundInterruptedMessage()
			}
			done = nil // Drain workers before releasing the lease.
		case <-ticker.C:
			controlCtx, stopControl := context.WithTimeout(context.Background(), 3*time.Second)
			control, err := a.redis.Eval(controlCtx, scanControlScript, []string{job.lockKey(), scanKey(job.ID) + ":cancel", scanKey(job.leaseID()) + ":cancel"}, job.leaseID()).Int()
			stopControl()
			if err != nil || control < 0 {
				if err != nil {
					log.Printf("扫描租约校验失败 job=%s error=%q", job.ID, err)
				}
				job.Status = "interrupted"
				job.Error = "任务租约失效或 Redis 连接中断，请重试"
				cancel()
			} else if control > 0 && job.Status == "running" {
				job.Status = "cancelled"
				cancel()
			}
			// Keep Redis progress responsive, but write durable database heartbeats
			// at a fixed interval instead of once for every completed address.
			publishProgress := job.Completed != publishedCompleted || time.Since(job.UpdatedAt) >= time.Second
			if asnRound {
				publishProgress = time.Since(lastRedisAttempt) >= asnScanProgressInterval
			}
			if publishProgress || job.Status != "running" {
				lastRedisAttempt = time.Now().UTC()
				job.UpdatedAt = lastRedisAttempt
				snapshotCtx, stopSnapshot := context.WithTimeout(context.Background(), 3*time.Second)
				err = a.persistScanRedis(snapshotCtx, &job)
				stopSnapshot()
				if err != nil {
					log.Printf("保存扫描 Redis 进度失败 job=%s error=%q", job.ID, err)
					if !asnRound && job.Status == "running" {
						job.Status = "interrupted"
						job.Error = "Redis 连接中断，请重试"
						cancel()
					}
				} else {
					publishedCompleted = job.Completed
				}
			}
			interval := scanHeartbeat
			if asnRound && a.scanPressure.level.Load() > 0 {
				interval *= 2
			}
			if job.Status != "running" || time.Since(lastDatabaseAttempt) >= interval {
				lastDatabaseAttempt = time.Now()
				heartbeat.Wait()
				snapshot := job
				snapshot.Results = nil
				write := func() {
					databaseCtx, stopDatabase := context.WithTimeout(context.Background(), 5*time.Second)
					defer stopDatabase()
					if err := a.persistScanDatabase(databaseCtx, &snapshot); err != nil {
						log.Printf("保存扫描数据库心跳失败 job=%s error=%q", snapshot.ID, err)
					}
				}
				if asnRound && job.Status == "running" {
					heartbeat.Go(write)
				} else {
					write()
				}
			}
		}
	}
}

func scanRoundContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(parent)
}

func scanRoundInterruptedMessage() string {
	return "服务停止，请重新测试"
}
func probeError(err error) string {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "连接或代理请求超时"
	}
	if errors.Is(err, context.Canceled) {
		return "测试已停止"
	}
	message := strings.ToLower(err.Error())
	if strings.HasPrefix(err.Error(), "Xray ") {
		return "Xray 启动或节点配置加载失败"
	}
	if strings.Contains(message, "unexpected response version") {
		return "VLESS 响应版本无效（代理握手失败）"
	}
	if strings.Contains(message, "certificate") || strings.Contains(message, "tls") {
		return "TLS 握手或证书校验失败"
	}
	return "代理连接失败（端口、传输握手或上游不可用）"
}

var (
	errScanNotFound = errors.New("scan not found")
	errScanBroken   = errors.New("scan unreadable")
)

// loadScan returns the task snapshot of the current user, or a sentinel error so
// callers can decide between an HTTP error and a silent fallback.
func (a *app) loadScan(ctx context.Context, id string) (*scanJob, error) {
	if len(id) != 32 {
		return nil, errScanNotFound
	}
	data, err := a.redis.Get(ctx, scanKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, errScanNotFound
	}
	if err != nil {
		return nil, err
	}
	var job scanJob
	if err = json.Unmarshal(data, &job); err != nil {
		return nil, errScanBroken
	}
	if job.UserID != ctx.Value(userContextKey{}).(user).ID {
		return nil, errScanNotFound
	}
	if (job.Status == "running" || job.Status == "waiting") && time.Since(job.UpdatedAt) > 50*time.Second {
		job.Status = "interrupted"
		job.Error = "任务进度已中断，请重新测试"
	}
	return &job, nil
}
func (a *app) readScan(w http.ResponseWriter, r *http.Request, id string) *scanJob {
	job, err := a.loadScan(r.Context(), id)
	if errors.Is(err, errScanNotFound) {
		apiError(w, 404, "测试任务不存在或已过期", nil)
		return nil
	}
	if errors.Is(err, errScanBroken) {
		apiError(w, 503, "任务数据无法读取", nil)
		return nil
	}
	if err != nil {
		apiError(w, 503, "任务服务暂时不可用", nil)
		return nil
	}
	return job
}
func (a *app) getScan(w http.ResponseWriter, r *http.Request) {
	if job := a.readScan(w, r, r.PathValue("id")); job != nil {
		respond(w, 200, job)
	}
}
func (a *app) latestScan(w http.ResponseWriter, r *http.Request) {
	key := latestKey(r.Context().Value(userContextKey{}).(user).ID)
	if protocol := r.URL.Query().Get("protocol"); protocol != "" {
		key += ":" + protocol
	}
	id, err := a.redis.Get(r.Context(), key).Result()
	if errors.Is(err, redis.Nil) {
		respond(w, 200, nil)
		return
	}
	if err != nil {
		apiError(w, 503, "任务服务暂时不可用", nil)
		return
	}
	if job := a.readScan(w, r, id); job != nil {
		respond(w, 200, job)
	}
}
func (a *app) cancelScan(w http.ResponseWriter, r *http.Request) {
	job := a.readScan(w, r, r.PathValue("id"))
	if job == nil {
		return
	}
	if job.TargetID == "" && job.Input.IntervalMinutes > 0 {
		if _, err := a.db.Exec(r.Context(), "UPDATE node_scan_schedules SET enabled=false WHERE protocol=$1 AND job_id=$2", job.Protocol, job.ID); err != nil {
			dbError(w, err)
			return
		}
	}
	if job.Status != "running" && job.Status != "waiting" {
		respond(w, 200, map[string]bool{"ok": true})
		return
	}
	if err := a.redis.Set(r.Context(), scanKey(job.ID)+":cancel", "1", scanTTL).Err(); err != nil {
		apiError(w, 503, "停止失败，请重试", nil)
		return
	}
	respond(w, 200, map[string]string{"status": "cancelling"})
}
