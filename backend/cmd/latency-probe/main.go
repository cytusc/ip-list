package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

var pingDelay = regexp.MustCompile(`(?i)(?:time|时间)[=<]\s*([0-9]+(?:\.[0-9]+)?)\s*ms`)
var pingNoReply = regexp.MustCompile(`(?m)^1 packets? transmitted, 0 (?:packets? )?received(?:,|$)`)

type config struct {
	Server string
	Token  string
	TLSPin string
}

type settings struct {
	ProbeID       string             `json:"probe_id"`
	Website       *websiteprobe.Task `json:"website,omitempty"`
	Mode          string             `json:"mode"`
	TCPPort       int                `json:"tcp_port"`
	IPs           []string           `json:"ips"`
	Interval      int                `json:"interval_seconds"`
	TimeoutMS     int                `json:"timeout_ms"`
	Concurrency   int                `json:"concurrency"`
	InterfaceName string             `json:"interface_name"`
}

type result struct {
	IP        string    `json:"ip"`
	DelayMS   float64   `json:"delay_ms"`
	Success   bool      `json:"success"`
	CheckedAt time.Time `json:"checked_at"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "screen-subscription" {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
		defer cancel()
		if err := runSubscriptionScreen(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "diagnose-urltest" {
		if err := runURLTestDiagnostic(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "select-urltest" {
		if err := runURLTestSelection(os.Args[2:], os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	server := flag.String("server", os.Getenv("PROBE_SERVER"), "网站地址，例如 https://example.com")
	token := flag.String("token", os.Getenv("PROBE_TOKEN"), "探针密钥")
	configPath := flag.String("config", "", "JSON 配置文件")
	tlsPin := flag.String("tls-pin", "", "服务器公钥 SHA-256（base64）")
	once := flag.Bool("once", false, "执行一轮检测并上报后退出")
	check := flag.Bool("check", false, "检查连接和鉴权后退出")
	referenceOnly := flag.Bool("download-reference-only", false, "Only poll bounded download comparison tasks; do not run latency or website jobs")
	flag.Parse()
	if *configPath != "" {
		content, err := os.ReadFile(*configPath)
		if err != nil {
			log.Fatal(err)
		}
		var cfg config
		if err = json.Unmarshal(content, &cfg); err != nil {
			log.Fatal(err)
		}
		*server, *token, *tlsPin = cfg.Server, cfg.Token, cfg.TLSPin
	}
	if *server == "" || *token == "" {
		log.Fatal("请设置 -server 和 -token，或设置 PROBE_SERVER、PROBE_TOKEN")
	}
	base := strings.TrimRight(*server, "/")
	client, err := newHTTPClient(*tlsPin)
	if err != nil {
		log.Fatal(err)
	}
	if *check {
		var cfg settings
		for attempt := 0; attempt < 3; attempt++ {
			cfg, err = loadSettings(client, base, *token)
			if err == nil {
				break
			}
			if attempt < 2 {
				time.Sleep(2 * time.Second)
			}
		}
		if err != nil {
			log.Fatal(err)
		}
		if _, err = exec.LookPath("ping"); cfg.Mode != "tcp" && runtime.GOOS != "windows" && err != nil {
			log.Fatal("未找到系统 ping，请先安装 iputils-ping")
		}
		iface, interfaceErr := measurementInterface(cfg.InterfaceName)
		if interfaceErr != nil {
			log.Fatal(interfaceErr)
		}
		logMeasurementInterface(cfg, iface)
		log.Printf("连接和鉴权成功：%d 个目标，间隔 %d 秒", len(cfg.IPs), cfg.Interval)
		return
	}
	if *referenceOnly {
		if !strings.HasPrefix(base, "https://") {
			log.Fatal("reference collector requires HTTPS")
		}
		endpoint := base + "/api/probe-agent/urltest/compare/"
		for {
			for _, protocol := range []string{"vmess", "vless"} {
				ran, err := runPreferredDownloadBatch(client, endpoint, *token, protocol)
				if err != nil {
					if *once {
						log.Fatalf("Reference comparison %s failed: %v", protocol, err)
					}
					log.Printf("Reference comparison %s failed: %v", protocol, err)
				}
				if ran || err != nil {
					break
				}
			}
			if *once {
				return
			}
			time.Sleep(5 * time.Minute)
		}
	}
	var tasks taskCache
	if !*once {
		go heartbeatLoop(client, base, *token)
		go websiteLoop(client, base, *token, &tasks)
		go urlTestLoop(client, base, *token)
	}
	var spoolDir string
	if *configPath == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			log.Fatal(err)
		}
		spoolDir = filepath.Join(cache, "ip-list-latency-probe")
	} else {
		spoolDir = filepath.Dir(*configPath)
	}
	var queue *windowQueue
	for {
		roundStarted := time.Now()
		settings := tasks.current(roundStarted)
		if *once {
			settings, err = loadSettings(client, base, *token)
			if err != nil {
				log.Fatal(err)
			}
		} else if settings.ProbeID == "" {
			time.Sleep(time.Second)
			continue
		}
		if !probeIDPattern.MatchString(settings.ProbeID) {
			log.Fatal("控制端未返回有效 probe_id，请先升级控制端")
		}
		path := filepath.Join(spoolDir, "pending-"+settings.ProbeID+".json")
		if queue == nil {
			queue = &windowQueue{legacy: path, dir: filepath.Join(spoolDir, "windows-"+settings.ProbeID)}
			if err := queue.seal(); err != nil {
				log.Fatal(err)
			}
			if *once {
				if err := queue.flush(client, base, *token); err != nil {
					log.Fatal(err)
				}
			} else {
				go queue.run(client, base, *token)
			}
		} else if path != queue.legacy {
			log.Fatal("探针身份已变更，请重启探针")
		}
		iface, interfaceErr := measurementInterface(settings.InterfaceName)
		if interfaceErr != nil {
			if *once {
				log.Fatal(interfaceErr)
			}
			log.Printf("停止本轮检测，未上报延迟：%v", interfaceErr)
			time.Sleep(30 * time.Second)
			continue
		}
		settings.InterfaceName = iface.Name
		logMeasurementInterface(settings, iface)
		if *once && settings.Website != nil {
			if err := reportWebsite(client, base, *token, settings, iface); err != nil {
				log.Fatal(err)
			}
		}
		results := runPings(settings)
		if len(results) > 0 {
			if *once {
				err = savePending(path, results, settings)
				if err == nil {
					err = flushPending(path, client, base, *token, 0)
				}
			} else {
				err = queue.append(results, settings)
			}
			if err != nil {
				log.Fatal(err)
			} else {
				ok := 0
				minDelay, maxDelay := math.Inf(1), 0.0
				for _, item := range results {
					if item.Success {
						ok++
						minDelay = math.Min(minDelay, item.DelayMS)
						maxDelay = math.Max(maxDelay, item.DelayMS)
					}
				}
				log.Printf("已检测 %d 个 IP：%d 可达，%d 未响应或不可达", len(results), ok, len(results)-ok)
				if ok == 0 {
					log.Printf("本轮目标全部未响应；请用系统 ping 检查同一目标，并检查物理出口、VPN/TUN 和防火墙。ICMP 无响应不等于代理端口不可用")
				}
				if ok > 0 {
					log.Printf("物理出口 %s 延迟范围：%.2f–%.2f ms", settings.InterfaceName, minDelay, maxDelay)
				}
			}
		}
		if *once {
			return
		}
		wait := time.Duration(settings.Interval) * time.Second
		if wait < 15*time.Second {
			wait = 15 * time.Second
		}
		time.Sleep(max(time.Second, wait-time.Since(roundStarted)))
	}
}

func newHTTPClient(tlsPin string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsPin != "" {
		expected, err := base64.StdEncoding.DecodeString(tlsPin)
		if err != nil || len(expected) != sha256.Size {
			return nil, fmt.Errorf("服务器公钥指纹格式无效")
		}
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			// A pinned public key replaces CA validation for private/self-signed sites.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return fmt.Errorf("服务器未提供证书")
				}
				actual := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
				if !bytes.Equal(expected, actual[:]) {
					return fmt.Errorf("服务器公钥指纹不匹配")
				}
				return nil
			},
		}
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func loadSettings(client *http.Client, base, token string) (settings, error) {
	var value settings
	err := requestJSON(client, http.MethodGet, base+"/api/probe-agent/targets", token, nil, &value)
	return value, err
}

var probeIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type resultBatch struct {
	ID      string   `json:"batch_id"`
	Mode    string   `json:"mode"`
	Port    int      `json:"tcp_port"`
	Results []result `json:"results"`
}

func newBatch(results []result, cfg settings) resultBatch {
	port := 0
	if cfg.Mode == "tcp" {
		port = cfg.TCPPort
	}
	mode := cfg.Mode
	if mode == "" {
		mode = "icmp"
	}
	return resultBatch{rand.Text(), mode, port, results}
}

func sendBatch(client *http.Client, base, token string, batch resultBatch) error {
	var ack struct{ Saved *int64 }
	if err := requestJSON(client, http.MethodPost, base+"/api/probe-agent/results", token, batch, &ack); err != nil {
		return err
	}
	if ack.Saved == nil || *ack.Saved < 0 || *ack.Saved > int64(len(batch.Results)) {
		return fmt.Errorf("无效的上报确认")
	}
	return nil
}

func savePending(path string, results []result, cfg settings) error {
	var batches []resultBatch
	for start := 0; start < len(results); start += 5000 {
		batches = append(batches, newBatch(results[start:min(start+5000, len(results))], cfg))
	}
	return writeBatches(path, batches)
}

func writeBatches(path string, batches []resultBatch) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(batches)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func retryableReportError(err error) bool {
	var networkErr net.Error
	return err != nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &networkErr) && networkErr.Timeout()) || strings.HasPrefix(err.Error(), "HTTP 5"))
}

func flushPending(path string, client *http.Client, base, token string, retryDelay time.Duration) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var batches []resultBatch
	if err := json.Unmarshal(data, &batches); err != nil {
		return err
	}
	for index, batch := range batches {
		for {
			err := sendBatch(client, base, token, batch)
			if err == nil {
				break
			}
			if strings.HasPrefix(err.Error(), "HTTP 409:") {
				log.Printf("探针配置已变更，停止补传旧模式：%v", err)
				break
			}
			if retryDelay <= 0 || !retryableReportError(err) {
				return err
			}
			log.Printf("待补传批次保留：%v", err)
			time.Sleep(retryDelay)
		}
		if index+1 < len(batches) {
			if err := writeBatches(path, batches[index+1:]); err != nil {
				return err
			}
		}
	}
	return os.Remove(path)
}

func requestJSON(client *http.Client, method, url, token string, body, output any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	features := "tcp-ping-v1,website-https-v1"
	if method == http.MethodGet {
		features += "," + websiteprobe.DiagnosticsFeature
	}
	req.Header.Set("X-Probe-Features", features)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		content, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(content)))
	}
	if output != nil {
		return json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(output)
	}
	_, err = io.Copy(io.Discard, response.Body)
	return err
}

func runPings(settings settings) []result {
	return runMeasurements(settings, measureTarget)
}

func measureTarget(ip netip.Addr, cfg settings, timeout time.Duration) (float64, bool, error) {
	if cfg.Mode != "tcp" && runtime.GOOS == "windows" {
		return windowsPing(ip, timeout, cfg.InterfaceName)
	}
	if cfg.Mode == "tcp" {
		delay, success := tcpPing(ip, cfg.TCPPort, timeout, cfg.InterfaceName)
		return delay, success, nil
	}
	return ping(ip, timeout, cfg.InterfaceName)
}

func runMeasurements(settings settings, measure func(netip.Addr, settings, time.Duration) (float64, bool, error)) []result {
	concurrency := settings.Concurrency
	if concurrency < 1 {
		concurrency = 64
	}
	if concurrency > 512 {
		concurrency = 512
	}
	timeout := time.Duration(settings.TimeoutMS) * time.Millisecond
	if timeout < 250*time.Millisecond {
		timeout = time.Second
	}
	jobs := make(chan string)
	results := make(chan result, len(settings.IPs))
	failures := make(chan error, len(settings.IPs))
	workers := concurrency
	if workers > len(settings.IPs) {
		workers = len(settings.IPs)
	}
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for rawIP := range jobs {
				ip, err := netip.ParseAddr(rawIP)
				if err != nil || !ip.Is4() {
					continue
				}
				started := time.Now().UTC()
				delay, success, err := measure(ip, settings, timeout)
				if err != nil {
					failures <- fmt.Errorf("IP %s：%w", ip, err)
					continue
				}
				results <- result{IP: ip.String(), DelayMS: delay, Success: success, CheckedAt: started}
			}
		}()
	}
	go func() {
		for _, ip := range settings.IPs {
			jobs <- ip
		}
		close(jobs)
		group.Wait()
		close(results)
		close(failures)
	}()
	items := make([]result, 0, len(settings.IPs))
	for item := range results {
		items = append(items, item)
	}
	count := 0
	for err := range failures {
		if count < 3 {
			log.Printf("本机检测错误，跳过结果上报：%v", err)
		}
		count++
	}
	if count > 0 {
		log.Printf("本轮 %d 个目标因本机检测错误未上报，不计为 IP 不可达", count)
	}
	return items
}

func ping(ip netip.Addr, timeout time.Duration, iface string) (float64, bool, error) {
	if !ip.Is4() {
		return 0, false, fmt.Errorf("仅支持 IPv4")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
	defer cancel()
	args := pingArgs(ip, timeout, iface)
	cmd := exec.CommandContext(ctx, "ping", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	return systemPingResult(cmd, runtime.GOOS)
}

func systemPingResult(cmd *exec.Cmd, goos string) (float64, bool, error) {
	output, err := cmd.Output()
	if err != nil {
		noReplyCode := 1
		if goos == "darwin" {
			noReplyCode = 2
		}
		if exit, ok := err.(*exec.ExitError); ok {
			if exit.ExitCode() == noReplyCode && len(bytes.TrimSpace(exit.Stderr)) == 0 && pingNoReply.Match(output) {
				return 0, false, nil
			}
			return 0, false, fmt.Errorf("ping: %w %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return 0, false, err
	}
	match := pingDelay.FindSubmatch(output)
	if len(match) != 2 {
		return 0, false, fmt.Errorf("系统 ping 未返回可解析的回包延迟")
	}
	var delay float64
	if _, err = fmt.Sscanf(string(match[1]), "%f", &delay); err != nil || math.IsNaN(delay) || math.IsInf(delay, 0) {
		return 0, false, fmt.Errorf("系统 ping 返回无效延迟")
	}
	if delay == 0 {
		delay = 0.01
	}
	return delay, true, nil
}

func pingArgs(ip netip.Addr, timeout time.Duration, iface string) []string {
	if runtime.GOOS == "windows" {
		return []string{"-4", "-n", "1", "-w", fmt.Sprint(timeout.Milliseconds()), ip.String()}
	}
	args := []string{"-n", "-c", "1"}
	if runtime.GOOS == "darwin" {
		args = append(args, "-W", fmt.Sprint(timeout.Milliseconds()))
		if iface != "" {
			args = append(args, "-b", iface)
		}
	} else {
		seconds := int(math.Ceil(timeout.Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		args = append(args, "-W", fmt.Sprint(seconds))
		if iface != "" {
			args = append(args, "-I", iface)
		}
	}
	args = append(args, ip.String())
	return args
}

// Never silently use the default route: TUN software may synthesize ICMP replies.
func measurementInterface(configured string) (net.Interface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return net.Interface{}, err
	}
	return selectMeasurementInterface(interfaces, strings.TrimSpace(configured), interfaceAddress)
}

func selectMeasurementInterface(interfaces []net.Interface, configured string, address func(net.Interface) string) (net.Interface, error) {
	candidates := []net.Interface{}
	for _, iface := range interfaces {
		if configured != "" && iface.Name != configured {
			continue
		}
		if !physicalInterface(iface) || address(iface) == "" {
			continue
		}
		candidates = append(candidates, iface)
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if configured != "" {
		return net.Interface{}, fmt.Errorf("出口网卡 %q 不存在、未连接或属于虚拟隧道；请填写已连接的物理网卡", configured)
	}
	if len(candidates) == 0 {
		return net.Interface{}, fmt.Errorf("未找到可用物理网卡，拒绝使用系统默认路由；请在探针编辑中配置出口网卡")
	}
	names := []string{}
	for _, iface := range candidates {
		names = append(names, iface.Name)
	}
	return net.Interface{}, fmt.Errorf("存在多个物理出口（%s），请在探针编辑中明确选择出口网卡", strings.Join(names, ", "))
}

func physicalInterface(iface net.Interface) bool {
	if iface.Flags&net.FlagUp == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 || len(iface.HardwareAddr) == 0 {
		return false
	}
	name := strings.ToLower(iface.Name)
	for _, prefix := range []string{"utun", "tun", "tap", "wg", "tailscale", "docker", "veth", "br-", "bridge", "virbr", "vmnet", "awdl", "llw", "anpi", "gif", "stf", "ipsec", "zt"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, marker := range []string{"clash", "mihomo", "sing-box", "wintun", "wireguard", "vpn", "loopback"} {
		if strings.Contains(name, marker) {
			return false
		}
	}
	return true
}

func interfaceAddress(iface net.Interface) string {
	addresses, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, raw := range addresses {
		prefix, err := netip.ParsePrefix(raw.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr()
		if ip.Is4() && ip.IsGlobalUnicast() {
			return ip.String()
		}
	}
	return ""
}

// Liveness must not depend on target count, ping timeouts or sampling interval.
func heartbeatLoop(client *http.Client, base, token string) {
	for {
		if err := requestJSON(client, http.MethodPost, base+"/api/probe-agent/heartbeat", token, nil, nil); err != nil {
			log.Printf("心跳失败: %v", err)
		}
		time.Sleep(20 * time.Second)
	}
}
