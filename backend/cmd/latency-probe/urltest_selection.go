package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"ipguard/backend/internal/ipguard"
)

const (
	urlTestMaxGapMS = 40
	selectionURL    = "http://cp.cloudflare.com/generate_204"
)

type urlTestPair struct {
	pingMS, urlMS float64
}

func (pair urlTestPair) gap() float64 { return math.Abs(pair.urlMS - pair.pingMS) }

func (pair urlTestPair) closeToPing(maxPingMS float64) bool {
	return pair.pingMS > 0 && pair.pingMS <= maxPingMS && pair.urlMS > 0 && pair.gap() <= urlTestMaxGapMS
}

func countryPingLimit(country string) float64 {
	switch country {
	case "HK", "MO":
		return 50
	case "TW":
		return 60
	case "JP", "KR":
		return 70
	case "SG":
		return 80
	case "MY", "TH", "VN", "PH", "ID", "KH", "LA", "MM", "BN", "TL":
		return 100
	case "US":
		return 160
	default:
		return 200
	}
}

func runURLTestSelection(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("select-urltest", flag.ContinueOnError)
	linkFile := flags.String("node-file", "", "包含一条 VLESS gRPC TLS 链接的文件")
	ipFile := flags.String("ip-file", "", "IPv4 候选文件，每行一个 IP")
	country := flags.String("country", "", "候选 IP 所属国家或地区的 ISO 两位代码（例如 HK）")
	interfaceName := flags.String("interface", "", "Ping 与 URLTest 共用的物理出口网卡")
	showAll := flags.Bool("all", false, "输出所有测得有效配对的 IP，便于核对差值")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *linkFile == "" || *ipFile == "" || len(strings.TrimSpace(*country)) != 2 || flags.NArg() != 0 {
		return fmt.Errorf("使用 select-urltest -node-file <节点文件> -ip-file <候选文件> -country <国家代码> [-interface <网卡>] [-all]")
	}
	maxPingMS := countryPingLimit(strings.ToUpper(strings.TrimSpace(*country)))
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
	newProxy, err := ipguard.NewVLESSGRPCProbe(strings.TrimSpace(strings.TrimPrefix(string(node), "\ufeff")), iface.Name)
	if err != nil {
		return err
	}
	log.Printf("出口 %s，地区 %s Ping 上限 %.0f ms，%d 个候选，每个 IP 测 3 轮", iface.Name, strings.ToUpper(strings.TrimSpace(*country)), maxPingMS, len(targets))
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
			proxy, err := newProxy(ip)
			if err != nil {
				return fmt.Errorf("%s 节点配置加载失败", ip)
			}
			defer proxy.Close()
			median, samples := measureURLTestPairs(ip, func(ip netip.Addr) (float64, bool, error) {
				return measureTarget(ip, settings{InterfaceName: iface.Name}, time.Second)
			}, func(ctx context.Context) (int, error) {
				return ipguard.MeasureProxyURLTest(ctx, proxy, selectionURL)
			})
			results[index] = result{ip: ip, median: median, samples: samples}
			return nil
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
		matched := item.median.closeToPing(maxPingMS)
		if matched {
			selected++
		}
		if matched || *showAll {
			if _, err := fmt.Fprintf(output, "%s,%.2f,%.0f,%.2f,%d\n", item.ip, item.median.pingMS, item.median.urlMS, item.median.gap(), item.samples); err != nil {
				return err
			}
		}
	}
	log.Printf("入选 %d/%d，Ping 超过 %.0f ms 或差值超过 %d ms %d 个，无有效配对 %d 个", selected, len(targets), maxPingMS, urlTestMaxGapMS, measured-selected, len(targets)-measured)
	return nil
}

func measureURLTestPairs(ip netip.Addr, ping func(netip.Addr) (float64, bool, error), urlTest func(context.Context) (int, error)) (urlTestPair, int) {
	var pairs []urlTestPair
	for range 3 {
		pingMS, success, err := ping(ip)
		if err != nil || !success || pingMS < 0 || math.IsNaN(pingMS) || math.IsInf(pingMS, 0) {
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
