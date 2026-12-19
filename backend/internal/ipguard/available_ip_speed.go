package ipguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"sync"
	"time"
)

const (
	availableIPSpeedRoundInterval      = 5 * time.Minute
	availableIPAutomaticSpeedTestBytes = 32 << 20
	availableIPSpeedTestURL            = "https://speed.cloudflare.com/__down?bytes=33554432"
	// A second CDN gives slow or regionally routed exits a fair measurement
	// instead of turning one bad route into "no successful download result".
	availableIPSpeedTestFallbackURL = "https://hkg.download.datapacket.com/100mb.bin"
	availableIPSpeedTestMinBytes    = 1 << 20
	availableIPSpeedSaveBatch       = 20
	availableIPSpeedTestWorkers     = 4
	availableIPSpeedTestRoundLimit  = 200
	availableIPSpeedGateSample      = 24
	availableIPSpeedGateForbidden   = 6
	availableIPSpeedGateNetworks    = 4
	availableIPSpeedMeasureWindow   = 10 * time.Second
	availableIPSpeedTestTimeout     = 25 * time.Second
)

type availableIPSpeedResult struct {
	status      int
	bytesRead   int64
	retryAfter  string
	Duration    int64   `json:"duration_ms"`
	SpeedMiBs   float64 `json:"speed_mib_s"`
	Engine      string  `json:"measurement_engine,omitempty"`
	LatencyMS   int     `json:"real_latency_ms,omitempty"`
	FirstMS     int     `json:"first_http_ms,omitempty"`
	ReusedMS    int     `json:"reused_http_ms,omitempty"`
	FailureKind string  `json:"failure_kind,omitempty"`
}

type availableIPSpeedSample struct {
	IP      netip.Addr
	Result  availableIPSpeedResult
	Success bool
}

type availableIPSpeedTest struct {
	Duration      int64      `json:"duration_ms"`
	SpeedMiBs     float64    `json:"speed_mib_s"`
	CheckedAt     time.Time  `json:"checked_at"`
	Success       bool       `json:"success"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	Engine        string     `json:"measurement_engine"`
	LatencyMS     *int       `json:"real_latency_ms"`
	FirstMS       *int       `json:"first_http_ms"`
	ReusedMS      *int       `json:"reused_http_ms"`
	FailureKind   string     `json:"failure_kind,omitempty"`
}

func (a *app) speedTestAvailableIP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IP string `json:"ip"`
	}
	if !decode(w, r, &input) {
		return
	}
	ip, err := netip.ParseAddr(input.IP)
	if err != nil || !ip.Is4() {
		apiError(w, 422, "请输入有效的 IPv4 地址", nil)
		return
	}
	var available bool
	if err = a.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM available_ip_snapshot s WHERE s.ip=$1::inet
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip))`, ip.String()).Scan(&available); err != nil {
		dbError(w, err)
		return
	}
	if !available {
		apiError(w, 409, "该 IP 已不在可用列表中，请刷新后重试", nil)
		return
	}
	var raw string
	if err = a.db.QueryRow(r.Context(), `SELECT share_uri FROM nodes WHERE name='HK2-gRPC' AND enabled AND share_uri<>'' ORDER BY id LIMIT 1`).Scan(&raw); err != nil {
		apiError(w, 503, "未找到启用的 HK2-gRPC 节点", nil)
		return
	}
	template, _, err := parseShare(raw)
	if err != nil || template["network"] != "grpc" {
		apiError(w, 503, "HK2-gRPC 节点配置无效", nil)
		return
	}
	testCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	result, err := testAvailableIPSpeed(testCtx, template, ip)
	cancel()
	if saveErr := a.saveAvailableIPSpeedResult(r.Context(), ip, result, err == nil); saveErr != nil {
		dbError(w, saveErr)
		return
	}
	if err != nil {
		message := "测速失败：HK2-gRPC 未完成本次测量"
		if result.FailureKind == "grpc_transport_forbidden" {
			message = "gRPC 传输返回 403，无法判定 IP 是否可用"
		}
		apiError(w, 502, message, map[string]string{"failure_kind": result.FailureKind, "measurement_engine": result.Engine})
		return
	}
	respond(w, http.StatusOK, result)
}

// Prefer the primary CDN and only spend a second sample when the first path
// is unusable or below the DNS threshold. The better live route wins, so a
// single bad peering path no longer hides a usable exit.
func testAvailableIPSpeed(ctx context.Context, template map[string]any, ip netip.Addr) (availableIPSpeedResult, error) {
	t, closeProbe, err := singBoxProbeTransport(ctx, template, ip, "")
	if err != nil {
		return availableIPSpeedResult{Engine: "sing-box", FailureKind: "core_start_failed"}, err
	}
	defer closeProbe()
	latencyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	latency, err := MeasureProxyLatencyDetails(latencyCtx, t, cloudProbeTarget)
	cancel()
	if err != nil {
		return availableIPSpeedResult{Engine: "sing-box", FailureKind: ProbeFailureKind(err)}, err
	}
	result, err := testSpeedSources(func(target string) (availableIPSpeedResult, error) {
		return downloadThroughput(ctx, t, target, availableIPAutomaticSpeedTestBytes)
	})
	result.Engine, result.LatencyMS = "sing-box", latency.BestMS
	result.FirstMS, result.ReusedMS = latency.FirstMS, latency.ReusedMS
	if err != nil {
		result.FailureKind = "download_failed"
		if ProbeFailureKind(err) == "grpc_transport_forbidden" {
			result.FailureKind = "grpc_transport_forbidden"
		}
	}
	return result, err
}

func testSpeedSources(download func(string) (availableIPSpeedResult, error)) (availableIPSpeedResult, error) {
	result, err := download(availableIPSpeedTestURL)
	if err == nil && result.SpeedMiBs >= dnsMinSpeedMiBs {
		return result, nil
	}
	fallback, fallbackErr := download(availableIPSpeedTestFallbackURL)
	if fallbackErr == nil && (err != nil || fallback.SpeedMiBs > result.SpeedMiBs) {
		return fallback, nil
	}
	return result, err
}

// A bounded sample makes one test cheap enough to cover the whole pool. Slow
// exits still get a result from the bytes received before the window closes;
// only addresses that cannot move 1 MiB in ten seconds are marked failed.
func downloadThroughput(ctx context.Context, transport http.RoundTripper, target string, maxBytes int64) (availableIPSpeedResult, error) {
	targetURL, err := url.Parse(target)
	if err != nil {
		return availableIPSpeedResult{}, err
	}
	if maxBytes <= 0 {
		maxBytes = availableIPAutomaticSpeedTestBytes
	}
	measureCtx, cancel := context.WithTimeout(ctx, availableIPSpeedMeasureWindow)
	defer cancel()
	request, err := http.NewRequestWithContext(measureCtx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return availableIPSpeedResult{}, err
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=0-%d", maxBytes-1))
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		return availableIPSpeedResult{}, err
	}
	defer response.Body.Close()
	result := availableIPSpeedResult{status: response.StatusCode, retryAfter: response.Header.Get("Retry-After")}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return result, fmt.Errorf("download server returned HTTP %d", response.StatusCode)
	}
	var downloaded int64
	var firstByte time.Time
	buffer := make([]byte, 32<<10)
	for downloaded < maxBytes {
		n, readErr := response.Body.Read(buffer[:min(int64(len(buffer)), maxBytes-downloaded)])
		if n > 0 {
			if firstByte.IsZero() {
				firstByte = time.Now()
			}
			downloaded += int64(n)
			result.bytesRead = downloaded
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if measureCtx.Err() != nil || errors.Is(readErr, context.DeadlineExceeded) {
				break
			}
			return result, readErr
		}
	}
	total := time.Since(started)
	if downloaded < availableIPSpeedTestMinBytes {
		if measureCtx.Err() != nil {
			return result, fmt.Errorf("下载测速在 %s 内仅收到 %d 字节: %w", availableIPSpeedMeasureWindow, downloaded, measureCtx.Err())
		}
		return result, fmt.Errorf("下载测速样本不足：%d 字节", downloaded)
	}
	transfer := total
	if !firstByte.IsZero() {
		transfer = time.Since(firstByte)
	}
	if transfer < 100*time.Millisecond {
		transfer = total
	}
	if transfer < time.Millisecond {
		transfer = time.Millisecond
	}
	if total < time.Millisecond {
		total = time.Millisecond
	}
	result.Duration = total.Milliseconds()
	result.SpeedMiBs = float64(downloaded) / (1 << 20) / transfer.Seconds()
	return result, nil
}

func (a *app) maintainAvailableIPSpeedTests(ctx context.Context) {
	ticker := time.NewTicker(availableIPSpeedRoundInterval)
	defer ticker.Stop()
	for {
		a.runAvailableIPSpeedTests(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) runAvailableIPSpeedTests(ctx context.Context) {
	if _, err := exec.LookPath(singBoxBinary()); err != nil {
		log.Print("sing-box missing; skip cloud throughput batch and preserve existing measurements")
		return
	}
	a.runAvailableIPSpeedRound(ctx, testAvailableIPSpeed)
}

func (a *app) runAvailableIPSpeedRound(ctx context.Context, measure func(context.Context, map[string]any, netip.Addr) (availableIPSpeedResult, error)) {
	var raw string
	if err := a.db.QueryRow(ctx, `SELECT share_uri FROM nodes WHERE name='HK2-gRPC' AND enabled AND share_uri<>'' ORDER BY id LIMIT 1`).Scan(&raw); err != nil {
		if ctx.Err() == nil {
			log.Print("定时 IP 测速跳过：无法读取已启用的 HK2-gRPC 测速模板；保留上次测量")
		}
		return
	}
	template, _, err := parseShare(raw)
	if err != nil || template["network"] != "grpc" {
		log.Print("定时 IP 测速跳过：HK2-gRPC 测速模板无效；保留上次测量")
		return
	}
	primary, secondary := pingTierProbeIDs()
	// Give each region's oldest due T1 a turn before filling the batch from the ordinary queue.
	rows, err := a.db.Query(ctx, `SELECT host(s.ip),s.country FROM available_ip_snapshot s
 LEFT JOIN available_ip_speed_tests t ON t.ip=s.ip
 LEFT JOIN latency_probe_t1_members m ON m.ip=s.ip AND m.unicom_id::text=$2 AND m.telecom_id::text=$3
 WHERE NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=s.ip)
 -- Preserve the current sample until its normal retry window. The ISP
 -- eligibility query independently requires a fresh sing-box result.
 AND (t.ip IS NULL OR t.checked_at <= now()-CASE
   WHEN NOT t.success THEN interval '5 minutes'
   WHEN t.speed_mib_s < CASE WHEN upper(s.country)='SG' THEN 3 ELSE 5 END THEN interval '15 minutes'
   ELSE interval '4 hours' END)
 ORDER BY (m.ip IS NOT NULL AND trim(s.country)<>'' AND row_number() OVER (
   PARTITION BY upper(trim(s.country)),m.ip IS NOT NULL ORDER BY t.checked_at NULLS FIRST,host(s.ip))=1) DESC,
   t.checked_at NULLS FIRST,host(s.ip)
 LIMIT $1`, availableIPSpeedTestRoundLimit, primary, secondary)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("读取可用 IP 测速列表失败: %v", err)
		}
		return
	}
	var ips []netip.Addr
	countries := map[netip.Addr]string{}
	for rows.Next() {
		var raw, country string
		if err = rows.Scan(&raw, &country); err != nil {
			break
		}
		var ip netip.Addr
		ip, err = netip.ParseAddr(raw)
		if err != nil {
			break
		}
		ips = append(ips, ip)
		countries[ip] = country
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("解析可用 IP 测速列表失败: %v", err)
		}
		return
	}
	if len(ips) == 0 {
		return
	}
	a.measureAvailableIPSpeeds(ctx, ips, countries, func(ctx context.Context, ip netip.Addr) (availableIPSpeedResult, error) {
		return measure(ctx, template, ip)
	})
}

func (a *app) measureAvailableIPSpeeds(ctx context.Context, ips []netip.Addr, countries map[netip.Addr]string, measure func(context.Context, netip.Addr) (availableIPSpeedResult, error)) {
	// A set of different prefixes failing at the same gRPC transport before
	// any HTTP 204 is evidence against the shared path, not against each IP.
	var pilot []availableIPSpeedSample
	if len(ips) >= availableIPSpeedGateSample {
		// Deferred rounds leave the queue unchanged. Rotate the pilot so
		// the next round does not repeatedly sample the same blocked subset.
		slot := time.Now().Unix() / int64(availableIPSpeedRoundInterval/time.Second)
		offset := int(slot * availableIPSpeedGateSample % int64(len(ips)))
		first, rest := availableIPSpeedPilotIPs(ips, offset)
		for sample := range a.startAvailableIPSpeedSamples(ctx, first, measure) {
			pilot = append(pilot, sample)
		}
		if ctx.Err() != nil {
			return
		}
		if blocked, forbidden, networks := availableIPSpeedPilotBlocked(pilot); blocked {
			log.Printf("IP speed batch deferred: reason=shared_grpc_403 pilot_tested=%d pilot_grpc_forbidden=%d pilot_forbidden_networks=%d skipped=%d persisted=0",
				len(pilot), forbidden, networks, len(rest))
			return
		}
		ips = rest
	}
	pending := make([]availableIPSpeedSample, 0, availableIPSpeedSaveBatch)
	failedCount, grpcForbiddenCount, latencyPassed, downloadPassed, downloadFailed := 0, 0, 0, 0, 0
	lowCount := 0
	tested := 0
	saveErrors := 0
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if saveErr := a.saveAvailableIPSpeedResults(ctx, pending); saveErr != nil {
			saveErrors++
		}
		pending = pending[:0]
	}
	record := func(sample availableIPSpeedSample) {
		tested++
		if sample.Result.LatencyMS > 0 {
			latencyPassed++
			if !sample.Success {
				downloadFailed++
			}
		}
		if sample.Success {
			downloadPassed++
		}
		if sample.Result.FailureKind == "grpc_transport_forbidden" {
			grpcForbiddenCount++
		} else if !sample.Success {
			failedCount++
		} else if !dnsSpeedPassed(countries[sample.IP], sample.Result.SpeedMiBs) {
			lowCount++
		}
		pending = append(pending, sample)
		if len(pending) >= availableIPSpeedSaveBatch {
			flush()
		}
	}
	for _, sample := range pilot {
		record(sample)
	}
	flush()
	samples := a.startAvailableIPSpeedSamples(ctx, ips, measure)
	// Under pressure, group short measurements but keep slow batches visible.
	ticker := time.NewTicker(time.Second * time.Duration(1+a.scanPressure.level.Load()))
	defer ticker.Stop()
	for samples != nil {
		select {
		case sample, ok := <-samples:
			if !ok {
				samples = nil
				continue
			}
			record(sample)
		case <-ticker.C:
			flush()
		}
	}
	flush()
	if tested > 0 {
		log.Printf("IP 测速完成 tested=%d failed=%d grpc_forbidden=%d low=%d save_errors=%d latency_passed=%d download_passed=%d download_failed_after_204=%d",
			tested, failedCount, grpcForbiddenCount, lowCount, saveErrors, latencyPassed, downloadPassed, downloadFailed)
	}
}

// Sample one candidate per /24 before using additional candidates from the
// same prefix. The remainder keeps its original queue order.
func availableIPSpeedPilotIPs(ips []netip.Addr, offset int) ([]netip.Addr, []netip.Addr) {
	first := make([]netip.Addr, 0, availableIPSpeedGateSample)
	chosen := make(map[netip.Addr]bool)
	seen := make(map[netip.Prefix]bool)
	for i := range ips {
		ip := ips[(offset+i)%len(ips)]
		prefix := netip.PrefixFrom(ip, 24).Masked()
		if !seen[prefix] {
			first = append(first, ip)
			seen[prefix], chosen[ip] = true, true
			if len(first) == cap(first) {
				break
			}
		}
	}
	rest := make([]netip.Addr, 0, len(ips)-len(first))
	for _, ip := range ips {
		if chosen[ip] {
			continue
		}
		if len(first) < cap(first) {
			first = append(first, ip)
		} else {
			rest = append(rest, ip)
		}
	}
	return first, rest
}

func availableIPSpeedPilotBlocked(pilot []availableIPSpeedSample) (bool, int, int) {
	forbidden, passed := 0, false
	networks := make(map[netip.Prefix]bool)
	for _, sample := range pilot {
		if sample.Success || sample.Result.LatencyMS > 0 {
			passed = true
		} else if sample.Result.FailureKind == "grpc_transport_forbidden" {
			forbidden++
			networks[netip.PrefixFrom(sample.IP, 24).Masked()] = true
		}
	}
	return !passed && forbidden >= availableIPSpeedGateForbidden && len(networks) >= availableIPSpeedGateNetworks, forbidden, len(networks)
}

func (a *app) startAvailableIPSpeedSamples(ctx context.Context, ips []netip.Addr, measure func(context.Context, netip.Addr) (availableIPSpeedResult, error)) <-chan availableIPSpeedSample {
	jobs := make(chan netip.Addr, len(ips))
	for _, ip := range ips {
		jobs <- ip
	}
	close(jobs)
	samples := make(chan availableIPSpeedSample, len(ips))
	var wg sync.WaitGroup
	for worker := 0; worker < availableIPSpeedTestWorkers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for len(jobs) > 0 {
				// Retire excess downloads between measurements, never during a sample.
				if worker >= a.scanPressure.limit(availableIPSpeedTestWorkers) {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
						continue
					}
				}
				ip, ok := <-jobs
				if !ok {
					return
				}
				if ctx.Err() != nil {
					return
				}
				testCtx, cancel := context.WithTimeout(ctx, availableIPSpeedTestTimeout)
				result, testErr := measure(testCtx, ip)
				cancel()
				samples <- availableIPSpeedSample{IP: ip, Result: result, Success: testErr == nil}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(samples)
	}()
	return samples
}

func (a *app) saveAvailableIPSpeedResult(ctx context.Context, ip netip.Addr, result availableIPSpeedResult, success bool) error {
	return a.saveAvailableIPSpeedResults(ctx, []availableIPSpeedSample{{IP: ip, Result: result, Success: success}})
}

// Keep speed-test persistence set-based: one round can contain hundreds of
// addresses, and one statement per address made the test loop mostly database
// round-trips. The same query remains safe for a single manual test.
func (a *app) saveAvailableIPSpeedResults(ctx context.Context, samples []availableIPSpeedSample) error {
	if len(samples) == 0 {
		return nil
	}
	rows := make([]struct {
		IP          string  `json:"ip"`
		Duration    int64   `json:"duration_ms"`
		SpeedMiBs   float64 `json:"speed_mib_s"`
		Success     bool    `json:"success"`
		Engine      string  `json:"measurement_engine"`
		LatencyMS   int     `json:"real_latency_ms"`
		FirstMS     int     `json:"first_http_ms"`
		ReusedMS    int     `json:"reused_http_ms"`
		FailureKind string  `json:"failure_kind"`
	}, len(samples))
	for i, sample := range samples {
		rows[i].IP = sample.IP.String()
		rows[i].Duration = sample.Result.Duration
		rows[i].SpeedMiBs = sample.Result.SpeedMiBs
		rows[i].Success = sample.Success
		rows[i].Engine = sample.Result.Engine
		if rows[i].Engine == "" {
			rows[i].Engine = "legacy"
		}
		rows[i].LatencyMS = sample.Result.LatencyMS
		rows[i].FirstMS, rows[i].ReusedMS = sample.Result.FirstMS, sample.Result.ReusedMS
		rows[i].FailureKind = sample.Result.FailureKind
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(ctx, `INSERT INTO available_ip_speed_tests(ip,duration_ms,speed_mib_s,checked_at,success,last_success_at,measurement_engine,real_latency_ms,first_http_ms,reused_http_ms,failure_kind)
 SELECT r.ip::inet,r.duration_ms,r.speed_mib_s,now(),r.success,CASE WHEN r.success THEN now() END,r.measurement_engine,nullif(r.real_latency_ms,0),nullif(r.first_http_ms,0),nullif(r.reused_http_ms,0),r.failure_kind
 FROM jsonb_to_recordset($1::jsonb) AS r(ip text,duration_ms bigint,speed_mib_s double precision,success boolean,measurement_engine text,real_latency_ms int,first_http_ms int,reused_http_ms int,failure_kind text)
 WHERE EXISTS(SELECT 1 FROM available_ip_snapshot s WHERE s.ip=r.ip::inet)
 AND NOT EXISTS(SELECT 1 FROM ip_blacklist b WHERE b.ip=r.ip::inet)
 ON CONFLICT(ip) DO UPDATE SET
 duration_ms=CASE WHEN excluded.success THEN excluded.duration_ms ELSE available_ip_speed_tests.duration_ms END,
 speed_mib_s=CASE WHEN excluded.success THEN excluded.speed_mib_s ELSE available_ip_speed_tests.speed_mib_s END,
 last_success_at=CASE WHEN excluded.success THEN excluded.last_success_at ELSE available_ip_speed_tests.last_success_at END,
 checked_at=excluded.checked_at,success=excluded.success,
 measurement_engine=excluded.measurement_engine,real_latency_ms=excluded.real_latency_ms,
 first_http_ms=excluded.first_http_ms,reused_http_ms=excluded.reused_http_ms,failure_kind=excluded.failure_kind`, string(data))
	return err
}
