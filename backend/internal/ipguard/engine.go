package ipguard

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log"
	"net/netip"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const (
	engineJobPending = "pending"
	engineJobRunning = "running"
	engineJobDone    = "done"
	engineJobFailed  = "failed"
)

// engineLocal is true inside the worker process. Schedules, patrol and
// automatic scans then execute in-process; the API enqueues instead.
var engineLocal bool

// EnableLocalEngine switches scan launching to in-process execution.
func EnableLocalEngine() { engineLocal = true }

func (a *app) enqueueEngineJob(ctx context.Context, jobID, kind string) error {
	if a.db == nil {
		return errors.New("数据库不可用")
	}
	_, err := a.db.Exec(ctx, `INSERT INTO engine_jobs(job_id,kind) VALUES($1,$2) ON CONFLICT(job_id) DO NOTHING`, jobID, kind)
	return err
}

// RunEngine consumes durable scan jobs. Jobs are claimed with SKIP LOCKED so a
// second worker process cannot execute the same scan twice.
func (a *app) RunEngine(ctx context.Context) {
	a.recoverQueuedScanJobs(ctx)
	a.recoverRunningEngineJobs(ctx)
	sem := make(chan struct{}, 4)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		var id, kind string
		err := a.db.QueryRow(ctx, `UPDATE engine_jobs SET status=$1,started_at=now()
		 WHERE job_id=(SELECT job_id FROM engine_jobs WHERE status=$2 ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		 RETURNING job_id,kind`, engineJobRunning, engineJobPending).Scan(&id, &kind)
		if errors.Is(err, pgx.ErrNoRows) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if err != nil {
			log.Printf("领取引擎任务失败: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		sem <- struct{}{}
		go func(jobID, kind string) {
			defer func() { <-sem }()
			err := a.executeEngineJob(ctx, kind, jobID)
			status, message := engineJobDone, ""
			if err != nil {
				status, message = engineJobFailed, err.Error()
			}
			if _, updateErr := a.db.Exec(context.Background(), `UPDATE engine_jobs SET status=$2,finished_at=now(),error=$3 WHERE job_id=$1`, jobID, status, message); updateErr != nil {
				log.Printf("更新引擎任务失败 job=%s error=%q", jobID, updateErr)
			}
		}(id, kind)
	}
}

// recoverQueuedScanJobs puts scans that were waiting in the queue back into
// engine_jobs after a graceful worker restart.
func (a *app) recoverQueuedScanJobs(ctx context.Context) {
	_, err := a.db.Exec(ctx, `INSERT INTO engine_jobs(job_id,kind)
		SELECT DISTINCT job_id,'node_scan' FROM node_scan_rounds
		WHERE status='queued' AND started_at > now()-interval '24 hours'
		ON CONFLICT(job_id) DO UPDATE SET status='pending',started_at=NULL,finished_at=NULL,error=NULL
		WHERE engine_jobs.status IN ('done','failed')`)
	if err != nil {
		log.Printf("恢复排队扫描失败: %v", err)
	}
}

// recoverRunningEngineJobs requeues ASN scans that were still waiting for a
// protocol lease when the worker stopped. Scans that had actually started
// remain failed so they are not silently duplicated.
func (a *app) recoverRunningEngineJobs(ctx context.Context) {
	rows, err := a.db.Query(ctx, `SELECT job_id FROM engine_jobs WHERE status='running' AND kind='node_scan'`)
	if err != nil {
		log.Printf("读取中断引擎任务失败: %v", err)
		if _, failErr := a.db.Exec(ctx, `UPDATE engine_jobs SET status='failed',finished_at=now(),error='worker restarted' WHERE status='running'`); failErr != nil {
			log.Printf("重置引擎任务失败: %v", failErr)
		}
		return
	}
	var resume []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			continue
		}
		raw, getErr := a.redis.Get(ctx, scanKey(id)).Bytes()
		if getErr != nil {
			continue
		}
		var job scanJob
		if json.Unmarshal(raw, &job) == nil && job.Queued && job.Status == "queued" {
			resume = append(resume, id)
		}
	}
	rows.Close()
	for _, id := range resume {
		if _, err := a.db.Exec(ctx, `UPDATE engine_jobs SET status='pending',started_at=NULL,finished_at=NULL,error=NULL WHERE job_id=$1`, id); err != nil {
			log.Printf("恢复排队任务失败 job=%s: %v", id, err)
		}
	}
	if _, err := a.db.Exec(ctx, `UPDATE engine_jobs SET status='failed',finished_at=now(),error='worker restarted' WHERE status='running'`); err != nil {
		log.Printf("重置引擎任务失败: %v", err)
	}
}

func (a *app) executeEngineJob(ctx context.Context, kind, jobID string) error {
	raw, err := a.redis.Get(ctx, scanKey(jobID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return errors.New("任务快照不存在或已过期")
	}
	if err != nil {
		return err
	}
	var job scanJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return errors.New("任务快照无法解析")
	}
	switch kind {
	case "node_scan":
		return a.executeNodeScan(ctx, job)
	case "cf_scan":
		return a.executeCFScan(ctx, job)
	default:
		return fmt.Errorf("未知任务类型 %s", kind)
	}
}

func (a *app) executeNodeScan(ctx context.Context, job scanJob) error {
	var shareURI, name string
	err := a.db.QueryRow(ctx, `SELECT share_uri,name FROM nodes WHERE id=$1 AND enabled=true AND share_uri<>''`, job.Input.NodeID).Scan(&shareURI, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		job.Status = "interrupted"
		job.Error = "节点已停用或删除，请重新选择"
		_ = a.persistScan(ctx, &job)
		return errors.New(job.Error)
	}
	if err != nil {
		return err
	}
	template, _, err := parseShare(shareURI)
	if err != nil {
		job.Status = "interrupted"
		job.Error = "节点链接无法解析"
		_ = a.persistScan(ctx, &job)
		return errors.New(job.Error)
	}
	fingerprint := md5.Sum([]byte(shareURI))
	job.ConfigHash = hex.EncodeToString(fingerprint[:])
	protocol := nodeConnectivityProtocol(shareURI)
	if protocol == "" {
		job.Status = "interrupted"
		job.Error = "连通性检测仅使用 gRPC 节点"
		_ = a.persistScan(ctx, &job)
		return errors.New(job.Error)
	}
	job.Protocol = protocol
	job.NodeName = name
	locked := false
	if job.Queued {
		if !a.waitForScanQueue(ctx, &job) {
			return nil
		}
		locked = true
		defer func() {
			if locked {
				a.releaseLock(job.lockKey(), job.ID)
			}
		}()
		if job.Input.PingFirst {
			// Ping a full 4096-address batch can exceed the normal 45-second
			// lease. Keep the queue lease alive through the prefilter; runScan
			// resumes its normal heartbeat once probing starts.
			if !a.extendScanLease(ctx, &job, 3*time.Minute) {
				job.Status = "interrupted"
				job.Error = "扫描租约续期失败"
				_ = a.persistScan(ctx, &job)
				return errors.New(job.Error)
			}
		}
	}
	if err := a.checkEngineScanScope(ctx, &job); err != nil {
		return err
	}
	var ips []netip.Addr
	if job.Scope == "incremental" {
		var checked []string
		checked, err = a.checkedScanIPs(ctx, job.CIDRs, protocol)
		if err == nil {
			var total int
			var targets iter.Seq[netip.Addr]
			dead := a.activeDeadPrefixes(ctx, job.CIDRs)
			total, targets, err = scanTargetsExcludingBlocks(job.CIDRs, checked, dead)
			if err == nil {
				ips = slices.Collect(targets)
				job.Total = total
			}
		}
	} else {
		var blocked []string
		blocked, err = a.blacklistIPs(ctx, job.CIDRs)
		if err == nil {
			var total int
			var targets iter.Seq[netip.Addr]
			total, targets, err = scanTargetsExcluding(job.CIDRs, blocked)
			if err == nil && total > 4096 {
				err = errors.New("所选网段去重后超过 4096 个 IP，请减少选择")
			}
			if err == nil {
				ips = slices.Collect(targets)
			}
		}
	}
	if err != nil {
		if job.Input.Source == "asn_region" && err.Error() == "请选择至少一个网段" {
			// Every address in this ASN chunk is already excluded by the IP
			// blacklist. That is a completed sweep,
			// not an interrupted task.
			finished := time.Now().UTC()
			job.Status, job.Error = "completed", ""
			job.Total, job.Completed, job.Success = 0, 0, 0
			job.Results = []scanResult{}
			job.FinishedAt = &finished
			_ = a.persistScan(ctx, &job)
			log.Printf("ASN 地区分片已被黑名单完整排除 job=%s ranges=%v", job.ID, job.CIDRs)
			return nil
		}
		job.Status = "interrupted"
		job.Error = err.Error()
		_ = a.persistScan(ctx, &job)
		return err
	}
	if job.Input.PingFirst && len(ips) > 0 {
		checked := len(ips)
		passed, pingErr := pingFilterIPs(ctx, ips, asnPingTimeout, job.Input.Concurrency)
		controlCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		control, controlErr := a.redis.Eval(controlCtx, scanControlScript, []string{job.lockKey(), scanKey(job.ID) + ":cancel"}, job.leaseID()).Int()
		stop()
		if ctx.Err() != nil {
			a.persistQueuedFinal(&job, "interrupted", scanRoundInterruptedMessage())
			return ctx.Err()
		}
		if controlErr != nil || control < 0 {
			a.persistQueuedFinal(&job, "interrupted", "任务租约失效或 Redis 连接中断，请重试")
			return errors.New(job.Error)
		}
		if control > 0 {
			a.persistQueuedFinal(&job, "cancelled", "任务在 Ping 预筛期间被停止")
			return nil
		}
		if pingErr != nil {
			log.Printf("ASN 地区 Ping 预筛不可用，直接测连通性 job=%s error=%q", job.ID, pingErr)
		} else {
			job.Input.PingChecked = checked
			job.Input.PingPassed = len(passed)
			deadBlocks := pingDeadPrefixStats(ips, passed)
			ips = excludePingDeadBlocks(ips, deadBlocks)
			job.Input.PingSkipped = checked - len(ips)
			log.Printf("ASN 地区 Ping 预筛 job=%s checked=%d passed=%d skipped=%d dead_blocks=%d", job.ID, checked, len(passed), job.Input.PingSkipped, len(deadBlocks))
		}
	}
	job.Total = len(ips)
	job.Completed, job.Success = 0, 0
	job.Results = []scanResult{}
	job.Status = "running"
	_ = a.persistScan(ctx, &job)
	locked = false // runScan releases the lease when the round finishes.
	a.runScan(job, job.Input, template, ips)
	return nil
}

func (a *app) executeCFScan(ctx context.Context, job scanJob) error {
	if err := a.checkEngineScanScope(ctx, &job); err != nil {
		return err
	}
	var targetURL, name string
	err := a.db.QueryRow(ctx, `SELECT url,name FROM cf_targets WHERE id=$1`, job.TargetID).Scan(&targetURL, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		job.Status = "interrupted"
		job.Error = "CF 目标已删除"
		_ = a.persistScan(ctx, &job)
		return errors.New(job.Error)
	}
	if err != nil {
		return err
	}
	job.URL = targetURL
	job.NodeName = name
	job.Input.URL = targetURL
	var checked []string
	if job.Scope == "incremental" {
		checked, err = a.checkedScanIPs(ctx, job.CIDRs, "")
	} else {
		checked, err = a.blacklistIPs(ctx, job.CIDRs)
	}
	if err != nil {
		return err
	}
	total, targets, err := scanTargetsExcluding(job.CIDRs, checked)
	if err != nil {
		return err
	}
	job.Total = total
	job.Completed, job.Success = 0, 0
	job.Results = []scanResult{}
	job.Status = "running"
	_ = a.persistScan(ctx, &job)
	defer a.releaseLock(cfLock, job.ID)
	a.runScanTargets(ctx, job, job.Input, nil, total, targets, nil)
	return nil
}

func (a *app) engineScanScopeAllowed(ctx context.Context, job *scanJob) (bool, error) {
	if len(job.Input.NetworkIDs) != 0 || job.Input.IntervalMinutes != 0 || len(job.CIDRs) == 0 {
		return false, nil
	}
	var valid bool
	err := a.db.QueryRow(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM unnest($1::text[]) AS r(cidr) WHERE NOT EXISTS (
  SELECT 1 FROM asn_prefixes p JOIN asns a ON a.id=p.asn_id
  WHERE p.prefix >>= r.cidr::cidr AND p.country=ANY(a.region_countries)
   AND ($2='' OR a.id::text=$2) AND ($3='' OR p.country=$3)
 ))`, job.CIDRs, job.Input.ASNID, job.Input.Country).Scan(&valid)
	return valid, err
}

func (a *app) checkEngineScanScope(ctx context.Context, job *scanJob) error {
	valid, err := a.engineScanScopeAllowed(ctx, job)
	if err != nil {
		return err
	}
	if valid {
		return nil
	}
	finished := time.Now().UTC()
	job.Status, job.Error, job.FinishedAt = "interrupted", "只允许检测 ASN 管理中当前勾选地区的网段", &finished
	a.releaseLock(job.lockKey(), job.ID)
	if err := a.persistScan(ctx, job); err != nil {
		return err
	}
	return errors.New(job.Error)
}
