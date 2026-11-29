package ipguard

import (
	"context"
	"log"
	"time"
)

// waitForScanQueue holds a queued ASN scan until the protocol lease is free.
// It deliberately does not hold a queue slot's scan data in memory; the job
// remains in Redis/PostgreSQL so it can be inspected or cancelled while waiting.
func (a *app) waitForScanQueue(ctx context.Context, job *scanJob) bool {
	job.Status = "queued"
	job.Error = ""
	if err := a.persistScan(ctx, job); err != nil {
		log.Printf("保存排队任务失败 job=%s: %v", job.ID, err)
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		cancelCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		cancelled, cancelErr := a.redis.Exists(cancelCtx, scanKey(job.ID)+":cancel").Result()
		cancel()
		if cancelErr == nil && cancelled > 0 {
			a.persistQueuedFinal(job, "cancelled", "任务在排队期间被停止")
			return false
		}

		locked, lockErr := a.redis.SetNX(ctx, job.lockKey(), job.ID, 45*time.Second).Result()
		if lockErr == nil && locked {
			job.Status = "running"
			return true
		}
		if lockErr != nil {
			log.Printf("排队任务获取租约失败 job=%s: %v", job.ID, lockErr)
		}

		select {
		case <-ctx.Done():
			// Leave the snapshot queued so the next worker start can recover it
			// instead of losing the task during a graceful restart.
			job.Status, job.Error = "queued", ""
			persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = a.persistScan(persistCtx, job)
			persistCancel()
			return false
		case <-ticker.C:
		}
	}
}

func (a *app) persistQueuedFinal(job *scanJob, status, message string) {
	job.Status, job.Error = status, message
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.persistScan(ctx, job); err != nil {
		log.Printf("保存排队任务最终状态失败 job=%s: %v", job.ID, err)
	}
}

// extendScanLease keeps the protocol lease alive through a long pre-scan
// stage (ICMP prefilter). runScan later resumes its normal 45-second heartbeat;
// without this extension a 4096-address ping pass can outlive the lease and
// immediately interrupt the subsequent connectivity round.
func (a *app) extendScanLease(ctx context.Context, job *scanJob, ttl time.Duration) bool {
	leaseCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := a.redis.Eval(leaseCtx, `
if redis.call('get',KEYS[1])==ARGV[1] then
  return redis.call('expire',KEYS[1],ARGV[2])
end
return 0`, []string{job.lockKey()}, job.leaseID(), int(ttl/time.Second)).Int()
	if err != nil {
		log.Printf("延长扫描租约失败 job=%s: %v", job.ID, err)
		return false
	}
	if result == 0 {
		log.Printf("延长扫描租约失败 job=%s: 租约已不属于当前任务", job.ID)
		return false
	}
	return true
}
