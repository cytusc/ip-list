package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"ipguard/backend/internal/ipguard"
)

const selectionURL = "http://cp.cloudflare.com/generate_204"
const onlineQualityURL = "https://www.google.com/generate_204"

type urlTestPair struct {
	pingMS, urlMS float64
}

func (pair urlTestPair) gap() float64 { return math.Abs(pair.urlMS - pair.pingMS) }

func runURLTestSelection(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("select-urltest", flag.ContinueOnError)
	linkFile := flags.String("node-file", "", "包含一条 VLESS gRPC 或 VMess WS TLS 链接的文件")
	ipFile := flags.String("ip-file", "", "IPv4 候选文件，每行一个 IP")
	country := flags.String("country", "", "候选 IP 所属国家或地区的 ISO 两位代码（例如 HK）")
	region := flags.String("region", "", "候选 IP 所属州或地区（日志标记）")
	city := flags.String("city", "", "候选 IP 所属城市（日志标记）")
	interfaceName := flags.String("interface", "", "Ping 与 URLTest 共用的物理出口网卡")
	showAll := flags.Bool("all", false, "输出所有测得有效配对的 IP，便于核对差值")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	code := strings.ToUpper(strings.TrimSpace(*country))
	if *linkFile == "" || *ipFile == "" || len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' || flags.NArg() != 0 {
		return fmt.Errorf("使用 select-urltest -node-file <节点文件> -ip-file <候选文件> -country <国家代码> [-region <州或地区>] [-city <城市>] [-interface <网卡>] [-all]")
	}
	node, err := os.ReadFile(*linkFile)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*ipFile)
	if err != nil {
		return err
	}
	var targets []netip.Addr
	seen := map[netip.Addr]bool{}
	for index, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		address := strings.TrimSpace(line)
		if address == "" {
			continue
		}
		ip, err := netip.ParseAddr(address)
		if err != nil || !ip.Is4() {
			return fmt.Errorf("候选文件第 %d 行需要一个 IPv4 地址", index+1)
		}
		if !seen[ip] {
			seen[ip] = true
			targets = append(targets, ip)
		}
	}
	if len(targets) == 0 {
		return fmt.Errorf("候选文件没有 IPv4 地址")
	}
	iface, err := measurementInterface(*interfaceName)
	if err != nil {
		return err
	}
	raw := strings.TrimSpace(strings.TrimPrefix(string(node), "\ufeff"))
	protocol, _, _ := strings.Cut(raw, "://")
	newProxy, err := ipguard.NewURLTestProbe(raw, iface.Name)
	if err != nil {
		return err
	}
	log.Printf("出口 %s，地区 %s，%d 个候选，每个 IP 测 3 轮", iface.Name, strings.TrimSpace(code+" "+*region+" "+*city), len(targets))
	type result struct {
		ip      netip.Addr
		median  urlTestPair
		samples int
	}
	results := make([]result, len(targets))
	var workers errgroup.Group
	workers.SetLimit(8)
	for index, ip := range targets {
		workers.Go(func() error {
			median, samples, err := measureProxy(ip, iface.Name, newProxy)
			results[index] = result{ip: ip, median: median, samples: samples}
			return err
		})
	}
	if err := workers.Wait(); err != nil {
		return err
	}
	sort.SliceStable(results, func(left, right int) bool {
		if results[left].median.urlMS != results[right].median.urlMS {
			return results[left].median.urlMS < results[right].median.urlMS
		}
		return results[left].median.gap() < results[right].median.gap()
	})
	if _, err := fmt.Fprintln(output, "ip,ping_ms,urltest_ms,gap_ms,paired_samples"); err != nil {
		return err
	}
	measured, selected := 0, 0
	for _, item := range results {
		if item.samples == 0 {
			continue
		}
		measured++
		matched := protocol != "vmess" || item.samples >= 2
		if matched {
			selected++
		}
		if matched || *showAll {
			if _, err := fmt.Fprintf(output, "%s,%.2f,%.0f,%.2f,%d\n", item.ip, item.median.pingMS, item.median.urlMS, item.median.gap(), item.samples); err != nil {
				return err
			}
		}
	}
	log.Printf("入选 %d/%d，有效配对数不足 %d 个，无有效配对 %d 个", selected, len(targets), measured-selected, len(targets)-measured)
	return nil
}

func measureProxy(ip netip.Addr, iface string, newProxy ipguard.URLTestProbeFactory) (urlTestPair, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport, closeProbe, err := newProxy(ctx, ip)
	if err != nil {
		return urlTestPair{}, 0, fmt.Errorf("%s 节点配置加载失败", ip)
	}
	defer closeProbe()
	pair, samples := measureURLTestPairs(ip, func(ip netip.Addr) (float64, bool, error) {
		return measureTarget(ip, settings{InterfaceName: iface}, time.Second)
	}, func(ctx context.Context) (int, error) {
		return ipguard.MeasureProxyURLTest(ctx, transport, selectionURL)
	})
	return pair, samples, nil
}

func urlTestLoop(client *http.Client, base, token string) {
	if !strings.HasPrefix(base, "https://") {
		return
	}
	poll := func(speedOnly bool) (time.Duration, bool) {
		delay := time.Minute
		idle := true
		for _, protocol := range []string{"vmess", "vless"} {
			wait, err := runURLTestBatch(client, base+"/api/probe-agent/urltest/", token, protocol, speedOnly, measureURLTestTask)
			if err != nil {
				log.Printf("%s 优选任务失败 (speed_only=%t): %v", protocol, speedOnly, err)
				idle = false
				continue
			}
			delay = min(delay, wait)
		}
		return delay, idle && delay == time.Minute
	}
	idle := make(chan struct{})
	go func() {
		for range idle {
			poll(true)
		}
	}()
	var nextComparison time.Time
	for {
		delay, ready := poll(false)
		// Reserve a bounded slot between latency batches. Unlike the old
		// backfill, a busy quality queue cannot starve the comparison lane.
		compared := false
		if os.Getenv("URLTEST_COMPARE_V2") == "1" && !time.Now().Before(nextComparison) {
			nextComparison = time.Now().Add(5 * time.Minute)
			for _, protocol := range []string{"vmess", "vless"} {
				ran, err := runPreferredDownloadBatch(client, base+"/api/probe-agent/urltest/compare/", token, protocol)
				if err != nil {
					log.Printf("%s 优选对照下载未完成: %v", protocol, err)
				}
				if ran || err != nil {
					compared = true
					break
				}
			}
		}
		// Never queue downloads behind an active download or wait for it.
		if ready && !compared {
			select {
			case idle <- struct{}{}:
			default:
			}
		}
		time.Sleep(delay)
	}
}

func runPreferredDownloadBatch(client *http.Client, endpoint, token, protocol string) (bool, error) {
	var task ipguard.PreferredDownloadTask
	query := "?protocol=" + protocol
	if err := requestJSON(client, http.MethodPost, endpoint+"claim"+query, token, nil, &task); err != nil {
		return false, err
	}
	if task.ID == "" {
		return false, nil
	}
	if !strings.HasPrefix(task.Node, protocol+"://") {
		return true, fmt.Errorf("优选对照下载协议不匹配")
	}
	iface, err := measurementInterface(task.Interface)
	if err != nil {
		return true, err
	}
	samples, err := ipguard.MeasurePreferredDownload(task.Node, task.IPs, iface.Name)
	if err != nil {
		return true, err
	}
	report := ipguard.PreferredDownloadReport{ID: task.ID, Samples: samples}
	url := endpoint + "results" + query
	err = requestJSON(client, http.MethodPost, url, token, report, nil)
	if retryableReportError(err) {
		// Same bounded report, same batch, no duplicate measurement.
		err = requestJSON(client, http.MethodPost, url, token, report, nil)
	}
	return true, err
}

func runURLTestBatch(client *http.Client, endpoint, token, protocol string, speedOnly bool, measure func(ipguard.URLTestTask) ([]ipguard.URLTestSample, error)) (time.Duration, error) {
	var task ipguard.URLTestTask
	deadline := time.Now().Add(3 * time.Minute)
	query := "?protocol=" + protocol + "&quality=pool"
	if speedOnly {
		query += "&speed=only"
	}
	if err := requestJSON(client, http.MethodPost, endpoint+"claim"+query, token, nil, &task); err != nil {
		return 0, err
	}
	if len(task.Targets) == 0 {
		return time.Minute, nil
	}
	if len(task.Targets) > 4 || task.Batch == "" {
		return 0, fmt.Errorf("无效的优选任务")
	}
	for _, target := range task.Targets {
		if !target.Quality || target.SpeedOnly != speedOnly || (speedOnly && len(task.Targets) != 1) {
			return 0, fmt.Errorf("优选任务类型不匹配")
		}
		if !strings.HasPrefix(target.Node, protocol+"://") {
			return 0, fmt.Errorf("优选任务协议不匹配")
		}
	}
	samples, err := measure(task)
	if err != nil {
		return 0, err
	}
	report := ipguard.URLTestReport{Batch: task.Batch, Samples: samples}
	for attempt := 1; ; attempt++ {
		err = requestJSON(client, http.MethodPost, endpoint+"results"+query, token, report, nil)
		if err == nil && attempt > 1 {
			log.Printf("%s 优选测速结果补传成功，第 %d 次提交", protocol, attempt)
		}
		backoff := time.Duration(attempt) * time.Second
		if attempt >= 3 || !retryableReportError(err) || client.Timeout <= 0 || time.Until(deadline) <= backoff+client.Timeout {
			return 5 * time.Second, err
		}
		time.Sleep(backoff)
	}
}

func measureURLTestTask(task ipguard.URLTestTask) ([]ipguard.URLTestSample, error) {
	iface, err := measurementInterface(task.Interface)
	if err != nil {
		return nil, err
	}
	samples := make([]ipguard.URLTestSample, len(task.Targets))
	var workers errgroup.Group
	workers.SetLimit(4)
	for index, target := range task.Targets {
		workers.Go(func() error {
			ip, err := netip.ParseAddr(target.IP)
			if err != nil || !ip.Is4() {
				return fmt.Errorf("优选任务需要 IPv4 地址")
			}
			samples[index].IP = target.IP
			if target.SpeedOnly && target.Quality {
				samples[index].Quality, err = ipguard.MeasureEntrySpeed(ip, target.Node, iface.Name)
				return err
			}
			if target.Quality {
				samples[index].Quality, err = ipguard.MeasureEntryQuality(ip, target.Node, iface.Name, onlineQualityURL, func() (float64, bool, error) {
					return measureTarget(ip, settings{InterfaceName: iface.Name}, time.Second)
				})
				return err
			}
			factory, err := ipguard.NewURLTestProbe(target.Node, iface.Name)
			if err != nil {
				log.Printf("%s 优选节点配置无效", ip)
				return nil
			}
			pair, count, err := measureProxy(ip, iface.Name, factory)
			if err == nil && pair.pingMS > 0 && (count >= 2 || !strings.HasPrefix(target.Node, "vmess://")) {
				samples[index].Ping = pair.pingMS
				samples[index].Delay = int(pair.urlMS)
			}
			return nil
		})
	}
	return samples, workers.Wait()
}

func measureURLTestPairs(ip netip.Addr, ping func(netip.Addr) (float64, bool, error), urlTest func(context.Context) (int, error)) (urlTestPair, int) {
	var pairs []urlTestPair
	for range 3 {
		pingMS, success, err := ping(ip)
		if err != nil || !success || pingMS <= 0 || math.IsNaN(pingMS) || math.IsInf(pingMS, 0) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		urlMS, err := urlTest(ctx)
		cancel()
		if err == nil && urlMS > 0 {
			pairs = append(pairs, urlTestPair{pingMS, float64(urlMS)})
		}
	}
	if len(pairs) == 0 {
		return urlTestPair{}, 0
	}
	slices.SortStableFunc(pairs, func(left, right urlTestPair) int { return cmp.Compare(left.gap(), right.gap()) })
	return pairs[len(pairs)/2], len(pairs)
}
