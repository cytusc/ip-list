package ipguard

import (
	"context"
	"fmt"
	"log"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

type scanPressure struct{ level atomic.Uint32 }

// Only reduce new background work. Existing leases and per-IP deadlines keep running.
func (p *scanPressure) limit(configured int) int {
	return max(1, configured>>p.level.Load())
}

type scanLoad struct {
	busy, total uint64
	load        float64
	wait        time.Duration
	canceled    int64
}

func (a *app) scanLoad() scanLoad {
	stat := a.db.Stat()
	s := scanLoad{wait: stat.EmptyAcquireWaitTime(), canceled: stat.CanceledAcquireCount()}
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fmt.Sscan(string(data), &s.load)
	}
	if data, err := os.ReadFile("/proc/stat"); err == nil {
		var user, nice, system, idle, ioWait, irq, softIRQ, steal uint64
		if _, err := fmt.Sscanf(string(data), "cpu %d %d %d %d %d %d %d %d", &user, &nice, &system, &idle, &ioWait, &irq, &softIRQ, &steal); err == nil {
			s.busy = user + nice + system + irq + softIRQ + steal
			s.total = s.busy + idle + ioWait
		}
	}
	return s
}

func pressureLevel(cpu, loadPerCore float64, wait time.Duration) uint32 {
	switch {
	case cpu >= .9 || loadPerCore >= 2 || wait >= time.Second:
		return 2
	case cpu >= .75 || loadPerCore >= 1 || wait >= 250*time.Millisecond:
		return 1
	default:
		return 0
	}
}

func (a *app) monitorScanPressure(ctx context.Context) {
	previous := a.scanLoad()
	var lastLevel uint32
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		current := a.scanLoad()
		var cpu float64
		if previous.total > 0 && current.total > previous.total && current.busy >= previous.busy {
			cpu = float64(current.busy-previous.busy) / float64(current.total-previous.total)
		}
		wait := current.wait - previous.wait
		level := pressureLevel(cpu, current.load/float64(runtime.NumCPU()), wait)
		if current.canceled > previous.canceled {
			level = 2
		}
		// Require two quieter samples before restoring concurrency.
		target := max(level, lastLevel)
		lastLevel = level
		if a.scanPressure.level.Swap(target) != target {
			log.Printf("scan_pressure level=%d cpu_unavailable=%.2f load=%.2f pool_wait=%s canceled=%d", target, cpu, current.load, wait, current.canceled-previous.canceled)
		}
		previous = current
	}
}
