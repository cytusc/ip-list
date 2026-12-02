package ipguard

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"time"
)

// A patrol is one explicitly started task. It owns the existing global lease
// until stopped, and never overlaps rounds or accumulates overdue work.
func (a *app) runScan(job scanJob, template map[string]any) error {
	return a.runPatrol(job, template, time.Duration(job.Input.IntervalMinutes)*time.Minute)
}

func (a *app) runPatrol(job scanJob, template map[string]any, interval time.Duration) error {
	defer a.releaseLock(job.lockKey(), job.ID)
	previous := map[string]scanResult{}
	job.Input.Concurrency = defaultNodeScanConcurrency
	for {
		candidates, err := a.loadPingCandidates(a.scanContext, job)
		if err != nil {
			a.persistQueuedFinal(&job, "interrupted", "读取 Ping 候选 IP 失败，请重试")
			return err
		}
		job.Input.PingFirst = false
		job.Input.PingChecked, job.Input.PingPassed, job.Input.PingSkipped = 0, len(candidates), 0
		if job.Input.Source == "asn_region" && len(job.CIDRs) == 1 {
			job.Input.PingChecked = cidrAddressCount(job.CIDRs[0])
			job.Input.PingSkipped = job.Input.PingChecked - job.Input.PingPassed
		}
		if job.Scope == "incremental" && len(candidates) > 0 {
			checked, err := a.checkedScanIPs(a.scanContext, job.CIDRs, job.Protocol)
			if err != nil {
				a.persistQueuedFinal(&job, "interrupted", "读取已测 IP 失败，请重试")
				return err
			}
			for _, raw := range checked {
				ip, _ := netip.ParseAddr(raw)
				delete(candidates, ip)
			}
		}
		targets := slices.Collect(maps.Keys(candidates))
		if interval > 0 {
			targets, job.Scope = patrolTargets(targets, previous, job.Round, job.Input.FullEvery)
		}
		if len(targets) > 4096 {
			message := "单次最多检测 4096 个 IP，请减少所选网段"
			a.persistQueuedFinal(&job, "interrupted", message)
			return errors.New(message)
		}
		job.Status = "running"
		job.Total, job.Completed, job.Success = len(targets), 0, 0
		if !a.savePatrol(&job) {
			return errors.New("保存扫描任务失败")
		}
		job = a.runScanTargets(a.scanContext, job, job.Input, template, len(targets), slices.Values(targets), previous)
		if interval == 0 || job.Status != "completed" {
			return nil
		}
		for _, result := range job.Results {
			previous[result.IP] = result
		}
		next := time.Now().UTC().Add(interval)
		job.NextRunAt = &next
		job.Status = "waiting"
		if !a.waitPatrol(&job) {
			return nil
		}
		job.Round++
		if len(job.Input.NetworkIDs) != 0 {
			for {
				cidrs, err := a.protocolRanges(a.scanContext, job.Input.NetworkIDs, job.Protocol)
				if err != nil {
					job.Status = "interrupted"
					job.Error = "读取协议网段失败"
					a.savePatrol(&job)
					return err
				}
				if len(cidrs) > 0 {
					job.CIDRs = cidrs
					break
				}
				// Keep the schedule visible and cancellable while all its ranges are disabled.
				next := time.Now().UTC().Add(interval)
				job.Status = "waiting"
				job.NextRunAt = &next
				job.Error = "当前协议池的所选网段均已禁用，恢复网段后自动继续"
				if !a.waitPatrol(&job) {
					return nil
				}
			}
		}
		job.Results = []scanResult{}
		job.Error = ""
		job.NextRunAt, job.FinishedAt = nil, nil
		job.StartedAt = time.Now().UTC()
	}
}

func patrolTargets(all []netip.Addr, previous map[string]scanResult, round, fullEvery int) ([]netip.Addr, string) {
	if round <= 1 || fullEvery <= 1 || (round-1)%fullEvery == 0 {
		return all, "full"
	}
	ips := make([]netip.Addr, 0, len(previous))
	for _, ip := range all {
		if previous[ip.String()].Status == "success" {
			ips = append(ips, ip)
		}
	}
	// An empty usable set must not cause empty patrols forever.
	if len(ips) == 0 {
		return all, "full"
	}
	return ips, "available"
}

func compareResult(result scanResult, previous map[string]scanResult) scanResult {
	old, exists := previous[result.IP]
	if !exists {
		if result.Status == "success" {
			result.Change = "new"
		}
		return result
	}
	if old.Status == "success" {
		delay := old.Delay
		result.PreviousDelay = &delay
		if result.Status == "failed" {
			result.Change = "lost"
		}
	} else if result.Status == "success" {
		result.Change = "recovered"
	}
	return result
}

func (a *app) savePatrol(job *scanJob) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return a.persistScan(ctx, job) == nil
}

func (a *app) waitPatrol(job *scanJob) bool {
	if !a.savePatrol(job) {
		return false
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timer := time.NewTimer(time.Until(*job.NextRunAt))
	defer timer.Stop()
	for {
		select {
		case <-a.scanContext.Done():
			job.Status, job.Error = "interrupted", "服务已停止，请重新启动巡检"
		case <-ticker.C:
		case <-timer.C:
		}
		// Check the lease and stop flag before launching a new round, too.
		if job.Status == "waiting" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			control, err := a.redis.Eval(ctx, scanControlScript, []string{job.lockKey(), scanKey(job.ID) + ":cancel"}, job.ID).Int()
			cancel()
			if err != nil || control < 0 {
				job.Status, job.Error = "interrupted", "任务租约失效或 Redis 连接中断，请重新启动巡检"
			} else if control > 0 {
				job.Status = "cancelled"
			}
		}
		if job.Status != "waiting" {
			job.NextRunAt = nil
			a.savePatrol(job)
			return false
		}
		if !time.Now().Before(*job.NextRunAt) {
			return true
		}
		if time.Since(job.UpdatedAt) >= scanHeartbeat && !a.savePatrol(job) {
			return false
		}
	}
}
