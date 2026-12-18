package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"ipguard/backend/internal/probebind"
	"log"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

func websiteLoop(client *http.Client, base, token string, tasks *taskCache) {
	for {
		started := time.Now()
		cfg, err := loadSettings(client, base, token)
		tasks.update(cfg, err, started)
		if err != nil {
			// requestJSON errors may contain a URL or arbitrary control-plane response text.
			log.Print("HTTPS 检测：读取配置失败，本轮未测量")
		} else if cfg.Website != nil {
			var iface net.Interface
			iface, err = measurementInterface(cfg.InterfaceName)
			if err != nil {
				log.Print("HTTPS 检测：测量网卡不可用，本轮未测量")
			} else if err := reportWebsite(client, base, token, cfg, iface); err != nil {
				log.Printf("HTTPS 检测：%v", err)
			}
		}
		time.Sleep(max(time.Second, 30*time.Second-time.Since(started)))
	}
}

func checkWebsiteWithRetry(ctx context.Context, check func() websiteprobe.Result) websiteprobe.Result {
	first := check()
	if first.ErrorKind != "timeout" && first.ErrorKind != "connection" {
		return first
	}
	select {
	case <-ctx.Done():
		return first
	case <-time.After(time.Second):
	}
	if ctx.Err() != nil {
		return first
	}
	return check()
}

func reportWebsite(client *http.Client, base, token string, cfg settings, iface net.Interface) error {
	source := interfaceAddress(iface)
	if source == "" {
		return fmt.Errorf("HTTPS 检测出口没有 IPv4 地址")
	}
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}, Control: func(_, _ string, raw syscall.RawConn) error { return probebind.Socket(raw, iface) }}
	return runWebsiteRound(context.Background(), client, base, token, cfg, func(ctx context.Context, ip string) websiteprobe.Result {
		return checkWebsiteWithRetry(ctx, func() websiteprobe.Result {
			checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			return cfg.Website.Check(checkCtx, ip, dialer, nil)
		})
	})
}

const websiteBatchSize = websiteprobe.DiagnosticsBatchLimit

func runWebsiteRound(parent context.Context, client *http.Client, base, token string, cfg settings, check func(context.Context, string) websiteprobe.Result) error {
	ctx, cancel := context.WithCancel(parent)
	jobs := make(chan string)
	results := make(chan websiteprobe.Result, min(len(cfg.Website.IPs), websiteBatchSize))
	var group sync.WaitGroup
	for range min(max(cfg.Concurrency, 1), 32) {
		group.Go(func() {
			for ip := range jobs {
				if ctx.Err() != nil {
					return
				}
				item := check(ctx, ip)
				select {
				case <-ctx.Done():
					return
				case results <- item:
				}
			}
		})
	}
	group.Go(func() {
		defer close(jobs)
		for _, ip := range cfg.Website.IPs {
			if addr, err := netip.ParseAddr(ip); err != nil || !addr.Is4() {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case jobs <- ip:
			}
		}
	})
	go func() {
		group.Wait()
		close(results)
	}()
	defer func() { cancel(); group.Wait() }()

	batch := make([]websiteprobe.Result, 0, websiteBatchSize)
	total := len(cfg.Website.IPs)
	batches, attempted, confirmed := 0, 0, 0
	failures := map[string]int{}
	var stop error
	flush := func() {
		if stop = ctx.Err(); stop != nil || len(batch) == 0 {
			return
		}
		batches++
		attempted += len(batch)
		saved, reason, fatal := postWebsiteBatch(ctx, client, base, token, batch, cfg.Website.Diagnostics)
		confirmed += saved
		if reason != "" {
			failures[reason]++
		}
		stop = fatal
		if stop != nil {
			cancel()
		}
		batch = batch[:0] // Never re-send or split an unconfirmed batch.
	}
	for item := range results {
		batch = append(batch, item)
		if len(batch) == websiteBatchSize || item.ErrorKind == "certificate" {
			flush()
			if stop != nil {
				break
			}
		}
	}
	if stop == nil {
		flush()
	}
	if len(failures) > 0 || stop != nil {
		stats := fmt.Sprintf("HTTPS 结果上报：尝试 %d 批/%d 条，服务端确认 %d 条，尝试未确认 %d 条，未尝试 %d 条，异常批次 %v",
			batches, attempted, confirmed, attempted-confirmed, total-attempted, failures)
		if stop != nil {
			return fmt.Errorf("%s；本轮已停止：%w", stats, stop)
		}
		return errors.New(stats)
	}
	return nil
}

// Returned reasons and errors are safe for logs: never include the target, token,
// raw HTTP/transport error, or response body. "saved" is a server acknowledgement,
// not proof of newly inserted rows (the endpoint can de-duplicate measurements).
func postWebsiteBatch(ctx context.Context, client *http.Client, base, token string, batch []websiteprobe.Result, diagnostics bool) (saved int, reason string, stop error) {
	payload, err := json.Marshal(map[string]any{"website_results": batch})
	if err != nil {
		return 0, "payload", nil
	}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, base+"/api/probe-agent/results", bytes.NewReader(payload))
	if err != nil {
		return 0, "request", nil
	}
	req.Header.Set("X-Probe-Features", "tcp-ping-v1,website-https-v1")
	if diagnostics {
		if header := websiteprobe.EncodeDiagnostics(batch); header != "" {
			req.Header.Set(websiteprobe.DiagnosticsHeader, header)
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "canceled", ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			return 0, "canceled", context.Canceled
		}
		return 0, "transport", nil
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code < 200 || code >= 300 {
		reason := fmt.Sprintf("HTTP_%d", code)
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return 0, reason, errors.New("上报鉴权被拒绝")
		}
		return 0, reason, nil
	}
	const maxAck = 4096
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAck+1))
	if ctx.Err() != nil {
		return 0, "canceled", ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return 0, "canceled", context.Canceled
	}
	var ack struct{ Saved *int }
	if err != nil || len(raw) > maxAck || json.Unmarshal(raw, &ack) != nil || ack.Saved == nil || *ack.Saved < 0 || *ack.Saved > len(batch) {
		return 0, "invalid_ack", nil
	}
	if *ack.Saved != len(batch) {
		return *ack.Saved, "partial_ack", nil
	}
	return *ack.Saved, "", nil
}
