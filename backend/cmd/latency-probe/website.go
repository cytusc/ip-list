package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

func websiteLoop(client *http.Client, base, token string) {
	for {
		started := time.Now()
		cfg, err := loadSettings(client, base, token)
		if err == nil && cfg.Website != nil {
			var iface net.Interface
			iface, err = measurementInterface(cfg.InterfaceName)
			if err == nil {
				err = reportWebsite(client, base, token, cfg, iface)
			}
		}
		if err != nil {
			log.Printf("HTTPS 检测暂停（未知，不上报目标失败）: %v", err)
		}
		time.Sleep(max(time.Second, 30*time.Second-time.Since(started)))
	}
}

func checkWebsiteWithRetry(check func() websiteprobe.Result) websiteprobe.Result {
	first := check()
	if first.ErrorKind != "timeout" && first.ErrorKind != "connection" {
		return first
	}
	time.Sleep(time.Second)
	return check()
}

func reportWebsite(client *http.Client, base, token string, cfg settings, iface net.Interface) error {
	source := interfaceAddress(iface, false)
	if source == "" {
		return fmt.Errorf("HTTPS 检测出口没有 IPv4 地址")
	}
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}, Control: func(_, _ string, raw syscall.RawConn) error { return bindSocket(raw, iface, false) }}
	jobs := make(chan string)
	results := make(chan websiteprobe.Result, len(cfg.Website.IPs))
	var group sync.WaitGroup
	for range min(max(cfg.Concurrency, 1), 32) {
		group.Go(func() {
			for ip := range jobs {
				results <- checkWebsiteWithRetry(func() websiteprobe.Result {
					ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
					defer cancel()
					return websiteprobe.Check(ctx, ip, cfg.Website.URL, dialer, nil)
				})
			}
		})
	}
	go func() {
		for _, ip := range cfg.Website.IPs {
			jobs <- ip
		}
		close(jobs)
		group.Wait()
		close(results)
	}()
	batch := make([]websiteprobe.Result, 0, 32)
	for item := range results {
		batch = append(batch, item)
		if len(batch) == 32 || item.ErrorKind == "certificate" {
			if err := requestJSON(client, http.MethodPost, base+"/api/probe-agent/results", token, map[string]any{"website_results": batch}, nil); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return requestJSON(client, http.MethodPost, base+"/api/probe-agent/results", token, map[string]any{"website_results": batch}, nil)
}
