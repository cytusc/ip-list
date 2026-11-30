package ipguard

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go4.org/netipx"
)

// ASN 地区后台测试的目标批次上限。一个批次最多 4096 个 IPv4 地址，既能
// 让单轮进度快照保持较小，也能让大 ASN 的多个地区轮转执行。
const asnRegionScanBatch = 4096

const asnRegionScanURL = "https://www.gstatic.com/generate_204"

// A short tick removes most of the idle gap after a 256-address seed batch.
// The protocol lease and hasActiveASNRegionScan still prevent duplicate jobs.
const asnRegionSchedulerTick = 15 * time.Second

// A known-responsive /24 and its same-/16 neighbors are cheap to recheck.
// Both are the local TASS "responsive prefix" set, not a permanent blacklist.
const (
	asnRegionSeed24Retry    = 24 * time.Hour
	asnRegionNeighborRetry  = 24 * time.Hour
	asnRegionSeedChunkRetry = 7 * 24 * time.Hour
)

type asnSeedTarget struct {
	asnID     string
	asnNumber int64
	cidr      string
	country   string
}

// asnRegionSource 是某个 ASN 当前选中地区对应的全部原始前缀。
type asnRegionSource struct {
	id        string
	number    int64
	countries []string
	prefixes  []asnRegionPrefix
}

type asnRegionPrefix struct {
	prefix  string
	country string
}

// maintainASNRegionScans 是后台自动测试的入口。它不经过配置弹窗，也不依赖
// networks 表；只读取 asns.region_countries 与 asn_prefixes，把工作切成
// 4096 个地址以内的批次后交给现有持久化扫描队列。
func (a *app) maintainASNRegionScans(ctx context.Context) {
	ticker := time.NewTicker(asnRegionSchedulerTick)
	defer ticker.Stop()

	a.runASNRegionScanScheduler(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.runASNRegionScanScheduler(ctx)
		}
	}
}

func (a *app) runASNRegionScanScheduler(ctx context.Context) {
	if ctx.Err() != nil || a.db == nil || a.redis == nil {
		return
	}
	if err := a.ensureASNRegionChunks(ctx); err != nil && ctx.Err() == nil {
		log.Printf("刷新 ASN 地区测试分片失败: %v", err)
		return
	}
	const maxActive = 2
	active, err := a.countActiveASNRegionScans(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("检查 ASN 地区测试队列失败: %v", err)
		}
		return
	}
	for active < maxActive {
		if err := a.launchNextASNRegionScan(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("创建 ASN 地区测试任务失败: %v", err)
			}
			return
		}
		active++
	}
}

func (a *app) countActiveASNRegionScans(ctx context.Context) (int, error) {
	var active int
	err := a.db.QueryRow(ctx, `SELECT count(*) FROM node_scan_rounds
 WHERE status IN ('queued','running')
  AND updated_at > now()-interval '3 minutes'`).Scan(&active)
	return active, err
}

// ensureASNRegionChunks 计算每个 ASN 选中前缀的指纹，只在地区选择或 ASN
// 前缀发生变化时重建分片；已经扫描过的分片保留 last_scan_at。
func (a *app) ensureASNRegionChunks(ctx context.Context) error {
	if _, err := a.db.Exec(ctx, `DELETE FROM asn_region_scan_chunks c
 WHERE NOT EXISTS(SELECT 1 FROM asns a WHERE a.id=c.asn_id AND cardinality(a.region_countries)>0)`); err != nil {
		return err
	}
	if _, err := a.db.Exec(ctx, `DELETE FROM asn_region_scan_state s
 WHERE NOT EXISTS(SELECT 1 FROM asns a WHERE a.id=s.asn_id AND cardinality(a.region_countries)>0)`); err != nil {
		return err
	}

	rows, err := a.db.Query(ctx, `SELECT a.id::text,a.asn_number,a.region_countries,
 COALESCE(p.prefix::text,''),COALESCE(p.country,'')
 FROM asns a
 LEFT JOIN asn_prefixes p ON p.asn_id=a.id AND p.country=ANY(a.region_countries)
 WHERE cardinality(a.region_countries)>0
 ORDER BY a.asn_number,p.prefix,p.country`)
	if err != nil {
		return err
	}
	sources := map[string]*asnRegionSource{}
	for rows.Next() {
		var id, prefix, country string
		var number int64
		var countries []string
		if err = rows.Scan(&id, &number, &countries, &prefix, &country); err != nil {
			rows.Close()
			return err
		}
		source := sources[id]
		if source == nil {
			source = &asnRegionSource{id: id, number: number, countries: countries}
			sources[id] = source
		}
		if prefix != "" {
			source.prefixes = append(source.prefixes, asnRegionPrefix{prefix: prefix, country: country})
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}

	states := map[string]struct {
		hash   string
		chunks int
	}{}
	stateRows, err := a.db.Query(ctx, `SELECT s.asn_id::text,s.source_hash,
 (SELECT count(*) FROM asn_region_scan_chunks c WHERE c.asn_id=s.asn_id)
 FROM asn_region_scan_state s`)
	if err != nil {
		return err
	}
	for stateRows.Next() {
		var id, hash string
		var chunks int
		if err = stateRows.Scan(&id, &hash, &chunks); err != nil {
			stateRows.Close()
			return err
		}
		states[id] = struct {
			hash   string
			chunks int
		}{hash: hash, chunks: chunks}
	}
	if err == nil {
		err = stateRows.Err()
	}
	stateRows.Close()
	if err != nil {
		return err
	}

	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return sources[ids[i]].number < sources[ids[j]].number
	})
	for _, id := range ids {
		source := sources[id]
		cidrs, countries := desiredASNChunks(source.prefixes)
		hash := hashASNPrefixes(source.prefixes)
		state := states[id]
		if state.hash == hash && state.chunks == len(cidrs) {
			continue
		}
		if err = a.replaceASNRegionChunks(ctx, source.id, cidrs, countries, hash); err != nil {
			return err
		}
	}
	return nil
}

func desiredASNChunks(prefixes []asnRegionPrefix) ([]string, []string) {
	type sourcePrefix struct {
		prefix  netip.Prefix
		country string
	}
	sources := make([]sourcePrefix, 0, len(prefixes))
	for _, source := range prefixes {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(source.prefix))
		if err != nil || !prefix.Addr().Is4() {
			log.Printf("跳过无效的 ASN 地区前缀 %s: %v", source.prefix, err)
			continue
		}
		sources = append(sources, sourcePrefix{prefix: prefix.Masked(), country: source.country})
	}
	// RIPE data contains overlapping parent and child prefixes, occasionally
	// with different country labels. Visit the larger block first and skip any
	// child fully covered by it, so a duplicate batch cannot overwrite an
	// earlier success with a failure. Adjacent blocks stay separate because
	// they may carry different country labels.
	sort.SliceStable(sources, func(i, j int) bool {
		if sources[i].prefix.Bits() != sources[j].prefix.Bits() {
			return sources[i].prefix.Bits() < sources[j].prefix.Bits()
		}
		return sources[i].prefix.String() < sources[j].prefix.String()
	})
	type chunk struct {
		cidr    string
		country string
	}
	chunks := make([]chunk, 0)
	var covered netipx.IPSetBuilder
	var coveredSet *netipx.IPSet
	for _, source := range sources {
		if coveredSet != nil && coveredSet.ContainsPrefix(source.prefix) {
			continue
		}
		parts, err := splitScanCIDR(source.prefix.String(), asnRegionScanBatch)
		if err != nil {
			log.Printf("跳过无效的 ASN 地区前缀 %s: %v", source.prefix, err)
			continue
		}
		for _, cidr := range parts {
			chunks = append(chunks, chunk{cidr: cidr, country: source.country})
		}
		covered.AddPrefix(source.prefix)
		coveredSet, _ = covered.IPSet()
	}
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].cidr < chunks[j].cidr })
	cidrs := make([]string, len(chunks))
	countries := make([]string, len(chunks))
	for i, item := range chunks {
		cidrs[i] = item.cidr
		countries[i] = item.country
	}
	return cidrs, countries
}

func hashASNPrefixes(prefixes []asnRegionPrefix) string {
	h := md5.New()
	for _, source := range prefixes {
		_, _ = fmt.Fprintf(h, "%s|%s\n", source.prefix, source.country)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *app) replaceASNRegionChunks(ctx context.Context, asnID string, cidrs, countries []string, hash string) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if len(cidrs) == 0 {
		if _, err = tx.Exec(ctx, `DELETE FROM asn_region_scan_chunks WHERE asn_id=$1::uuid`, asnID); err != nil {
			return err
		}
	} else {
		if _, err = tx.Exec(ctx, `DELETE FROM asn_region_scan_chunks
 WHERE asn_id=$1::uuid AND NOT (cidr = ANY($2::cidr[]))`, asnID, cidrs); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO asn_region_scan_chunks(asn_id,cidr,country)
 SELECT $1::uuid,c::cidr,cc FROM unnest($2::text[],$3::text[]) AS u(c,cc)
 ON CONFLICT(asn_id,cidr) DO UPDATE SET country=EXCLUDED.country`, asnID, cidrs, countries); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO asn_region_scan_state(asn_id,source_hash,updated_at)
 VALUES($1::uuid,$2,now()) ON CONFLICT(asn_id) DO UPDATE SET source_hash=EXCLUDED.source_hash,updated_at=now()`, asnID, hash); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// splitScanCIDR 把一个 IPv4 CIDR 切成不超过 maxAddrs 个地址的分片。例如
// /16 会切成 16 个 /20；/24 仍保持为一个 /24。
func splitScanCIDR(raw string, maxAddrs int) ([]string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() {
		return nil, errors.New("仅支持 IPv4 CIDR")
	}
	if maxAddrs <= 0 {
		maxAddrs = asnRegionScanBatch
	}
	bits := prefix.Bits()
	addresses := uint64(1) << uint(32-bits)
	if bits >= 32 || addresses <= uint64(maxAddrs) {
		return []string{prefix.String()}, nil
	}

	chunkBits := bits
	for chunkBits < 32 && (uint64(1)<<uint(32-chunkBits)) > uint64(maxAddrs) {
		chunkBits++
	}
	blockSize := uint64(1) << uint(32-chunkBits)
	blocks := uint64(1) << uint(chunkBits-bits)
	base := uint64(ipv4ToUint32(prefix.Addr()))
	out := make([]string, 0, blocks)
	for i := uint64(0); i < blocks; i++ {
		addr := uint32ToAddr(uint32(base + i*blockSize))
		out = append(out, fmt.Sprintf("%s/%d", addr, chunkBits))
	}
	return out, nil
}

func ipv4ToUint32(addr netip.Addr) uint32 {
	bytes := addr.As4()
	return uint32(bytes[0])<<24 | uint32(bytes[1])<<16 | uint32(bytes[2])<<8 | uint32(bytes[3])
}

func uint32ToAddr(value uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
}

func cidrAddressCount(cidr string) int {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return 1
	}
	return int(uint64(1) << uint(32-prefix.Bits()))
}

// syncASNRegionSeedTargets projects current available IPs back to their /24
// prefixes. Those prefixes are the local equivalent of TASS responsive
// prefixes: they already produced a usable host, so they get priority over
// blind /20 chunks. New successes appear in node_ip_pool and become seeds on
// the next scheduler tick, which makes the set self-expanding.
func (a *app) syncASNRegionSeedTargets(ctx context.Context, configHash string) error {
	if configHash == "" {
		return nil
	}
	_, err := a.db.Exec(ctx, `INSERT INTO asn_region_scan_seed_targets
 (config_hash,asn_id,cidr,country)
 SELECT DISTINCT $1::text,a.id,network(set_masklen(p.ip,24))::cidr,ap.country
 FROM node_ip_pool p
 JOIN asn_prefixes ap ON p.ip <<= ap.prefix
 JOIN asns a ON a.id=ap.asn_id
 WHERE p.protocol=$2 AND p.config_hash=$1 AND p.available
  AND cardinality(a.region_countries)>0
  AND ap.country=ANY(a.region_countries)
 ON CONFLICT(config_hash,asn_id,cidr) DO NOTHING`, configHash, connectivityProtocol)
	return err
}

// syncASNRegionNeighborTargets projects each seed /24 to its immediate
// neighbors in the same /16. This is the cheap discovery step: 256 addresses
// per neighbor instead of 4096 addresses for the parent /20.
func (a *app) syncASNRegionNeighborTargets(ctx context.Context, configHash string) error {
	if configHash == "" {
		return nil
	}
	_, err := a.db.Exec(ctx, `INSERT INTO asn_region_scan_neighbor_targets
 (config_hash,asn_id,cidr,country,source_cidr)
 SELECT DISTINCT s.config_hash,s.asn_id,
  network(set_masklen(s.cidr::inet+d.delta,24))::cidr,s.country,s.cidr
 FROM asn_region_scan_seed_targets s
 CROSS JOIN (VALUES(-256),(256)) AS d(delta)
 WHERE s.config_hash=$1
  AND network(set_masklen(s.cidr::inet,16)) = network(set_masklen(s.cidr::inet+d.delta,16))
 ON CONFLICT(config_hash,asn_id,cidr) DO NOTHING`, configHash)
	return err
}

// markDuplicateASNRegionTargets records a completed scan's timestamp on the
// same /24 in other ASN target rows. A /24 is one physical address range:
// scanning it once is enough for every ASN that references it.
func (a *app) markDuplicateASNRegionTargets(ctx context.Context, configHash string) error {
	if configHash == "" {
		return nil
	}
	if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_seed_targets s
 SET last_scan_at=r.finished_at,last_job_id=r.job_id
 FROM node_scan_rounds r
 WHERE s.config_hash=$1 AND r.cidrs[1]::cidr=s.cidr
  AND r.input->>'source'='asn_region'
  AND r.status='completed' AND r.finished_at > now()-interval '24 hours'
  AND (s.last_scan_at IS NULL OR s.last_scan_at < r.finished_at)`, configHash); err != nil {
		return err
	}
	_, err := a.db.Exec(ctx, `UPDATE asn_region_scan_neighbor_targets n
 SET last_scan_at=r.finished_at,last_job_id=r.job_id
 FROM node_scan_rounds r
 WHERE n.config_hash=$1 AND r.cidrs[1]::cidr=n.cidr
  AND r.input->>'source'='asn_region'
  AND r.status='completed' AND r.finished_at > now()-interval '24 hours'
  AND (n.last_scan_at IS NULL OR n.last_scan_at < r.finished_at)`, configHash)
	return err
}

func (a *app) nextASNNeighborTarget(ctx context.Context, configHash string) (asnSeedTarget, bool, error) {
	var target asnSeedTarget
	err := a.db.QueryRow(ctx, `SELECT n.asn_id::text,a.asn_number,n.cidr::text,n.country
 FROM asn_region_scan_neighbor_targets n
 JOIN asns a ON a.id=n.asn_id
 WHERE n.config_hash=$1 AND n.country=ANY(a.region_countries)
  AND NOT EXISTS(SELECT 1 FROM asn_region_scan_seed_targets s
   WHERE s.config_hash=n.config_hash AND s.asn_id=n.asn_id AND s.cidr=n.cidr)
  AND NOT EXISTS(SELECT 1 FROM node_scan_rounds r
   WHERE r.cidrs[1]::cidr=n.cidr AND r.status IN ('queued','running','completed')
    AND r.input->>'source'='asn_region'
    AND r.updated_at > now()-interval '24 hours')
  AND (n.last_scan_at IS NULL OR n.last_scan_at < now()-make_interval(hours=>$2))
 ORDER BY (SELECT count(*) FROM node_ip_pool p
   WHERE p.protocol='grpc' AND p.config_hash=n.config_hash AND p.available AND p.ip <<= n.source_cidr) DESC,
  n.last_scan_at NULLS FIRST,n.cidr
 LIMIT 1`, configHash, int(asnRegionNeighborRetry/time.Hour)).Scan(&target.asnID, &target.asnNumber, &target.cidr, &target.country)
	if errors.Is(err, pgx.ErrNoRows) {
		return asnSeedTarget{}, false, nil
	}
	if err != nil {
		return asnSeedTarget{}, false, err
	}
	return target, true, nil
}

func (a *app) nextASNSeedTarget(ctx context.Context, configHash string) (asnSeedTarget, bool, error) {
	var target asnSeedTarget
	err := a.db.QueryRow(ctx, `SELECT s.asn_id::text,a.asn_number,s.cidr::text,s.country
 FROM asn_region_scan_seed_targets s
 JOIN asns a ON a.id=s.asn_id
 WHERE s.config_hash=$1 AND s.country=ANY(a.region_countries)
  AND NOT EXISTS(SELECT 1 FROM node_scan_rounds r
   WHERE r.cidrs[1]::cidr=s.cidr AND r.status IN ('queued','running','completed')
    AND r.input->>'source'='asn_region'
    AND r.updated_at > now()-interval '24 hours')
  AND (s.last_scan_at IS NULL OR s.last_scan_at < now()-make_interval(hours=>$2))
 ORDER BY (SELECT count(*) FROM node_ip_pool p
   WHERE p.protocol='grpc' AND p.config_hash=s.config_hash AND p.available AND p.ip <<= s.cidr) DESC,
  s.last_scan_at NULLS FIRST,s.cidr
 LIMIT 1`, configHash, int(asnRegionSeed24Retry/time.Hour)).Scan(&target.asnID, &target.asnNumber, &target.cidr, &target.country)
	if errors.Is(err, pgx.ErrNoRows) {
		return asnSeedTarget{}, false, nil
	}
	if err != nil {
		return asnSeedTarget{}, false, err
	}
	return target, true, nil
}

func (a *app) nextASNSeedChunk(ctx context.Context, configHash string) (asnSeedTarget, bool, error) {
	var target asnSeedTarget
	err := a.db.QueryRow(ctx, `SELECT a.id::text,a.asn_number,c.cidr::text,c.country
 FROM asn_region_scan_chunks c
 JOIN asns a ON a.id=c.asn_id
 WHERE c.country=ANY(a.region_countries)
  AND (c.last_scan_at IS NULL OR c.last_scan_at < now()-make_interval(days=>$2))
  AND EXISTS(SELECT 1 FROM node_ip_pool p
   WHERE p.protocol='grpc' AND p.config_hash=$1 AND p.available AND p.ip <<= c.cidr)
 ORDER BY c.last_scan_at NULLS FIRST,c.cidr
 LIMIT 1`, configHash, int(asnRegionSeedChunkRetry/(24*time.Hour))).Scan(&target.asnID, &target.asnNumber, &target.cidr, &target.country)
	if errors.Is(err, pgx.ErrNoRows) {
		return asnSeedTarget{}, false, nil
	}
	if err != nil {
		return asnSeedTarget{}, false, err
	}
	return target, true, nil
}

func (a *app) launchNextASNRegionScan(ctx context.Context) error {
	nodeID, nodeName, share, err := a.asnRegionScanNode(ctx)
	if err != nil {
		return err
	}
	if share == "" {
		return errors.New("没有可用的 gRPC 连通性测试节点")
	}
	fingerprint := md5.Sum([]byte(share))
	configHash := hex.EncodeToString(fingerprint[:])

	// Seed and neighbor sync are optimizations. If they fail, do not fall
	// back to blind /20 scans; the next tick retries the seed projection.
	if err = a.syncASNRegionSeedTargets(ctx, configHash); err != nil {
		log.Printf("刷新 ASN 响应前缀种子失败 config=%s: %v", configHash, err)
		return nil
	}
	if err = a.markDuplicateASNRegionTargets(ctx, configHash); err != nil {
		log.Printf("同步 ASN 重复前缀进度失败 config=%s: %v", configHash, err)
	}
	seed, ok, seedErr := a.nextASNSeedTarget(ctx, configHash)
	if seedErr != nil {
		return seedErr
	}
	if ok {
		return a.launchASNRegionJob(ctx, nodeID, nodeName, configHash, seed, "seed24")
	}
	if err = a.syncASNRegionNeighborTargets(ctx, configHash); err != nil {
		log.Printf("刷新 ASN 相邻前缀失败 config=%s: %v", configHash, err)
		return nil
	}
	if err = a.markDuplicateASNRegionTargets(ctx, configHash); err != nil {
		log.Printf("同步 ASN 重复前缀进度失败 config=%s: %v", configHash, err)
	}
	neighbor, ok, neighborErr := a.nextASNNeighborTarget(ctx, configHash)
	if neighborErr != nil {
		return neighborErr
	}
	if ok {
		return a.launchASNRegionJob(ctx, nodeID, nodeName, configHash, neighbor, "neighbor")
	}
	// The responsive set is exhausted for this retry window. Do not spend
	// the remaining budget on another blind 4096-address /20 batch.
	return nil
}

func (a *app) launchASNRegionJob(ctx context.Context, nodeID, nodeName, configHash string, target asnSeedTarget, kind string) error {
	userID := "system"
	_ = a.db.QueryRow(ctx, `SELECT id::text FROM users ORDER BY created_at,id LIMIT 1`).Scan(&userID)

	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return err
	}
	jobID := hex.EncodeToString(idBytes)
	now := time.Now().UTC()
	job := scanJob{
		ID:        jobID,
		Input:     scanInput{NodeID: nodeID, CIDRs: []string{target.cidr}, URL: asnRegionScanURL, Timeout: 5000, Concurrency: defaultNodeScanConcurrency, Source: "asn_region", ASNID: target.asnID, ASNNumber: target.asnNumber, Country: target.country, PingFirst: true},
		Protocol:  connectivityProtocol,
		Round:     1,
		Scope:     "full",
		Queued:    true,
		Status:    "queued",
		StartedAt: now,
		UpdatedAt: now,
		UserID:    userID,
		NodeName:  nodeName,
		URL:       asnRegionScanURL,
		CIDRs:     []string{target.cidr},
		Total:     cidrAddressCount(target.cidr),
		Results:   []scanResult{},
	}
	if err := a.persistScan(ctx, &job); err != nil {
		return err
	}
	if err := a.enqueueEngineJob(ctx, job.ID, "node_scan"); err != nil {
		a.discardScanRecord(ctx, job.ID)
		_, _ = a.db.Exec(ctx, "DELETE FROM engine_jobs WHERE job_id=$1", job.ID)
		return err
	}
	switch kind {
	case "seed24":
		if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_seed_targets
 SET last_scan_at=now(),last_job_id=$4
 WHERE config_hash=$1 AND asn_id=$2::uuid AND cidr=$3::cidr`, configHash, target.asnID, target.cidr, job.ID); err != nil {
			log.Printf("更新 ASN 响应前缀进度失败 asn=%d cidr=%s job=%s: %v", target.asnNumber, target.cidr, job.ID, err)
		}
	case "neighbor":
		if _, err := a.db.Exec(ctx, `UPDATE asn_region_scan_neighbor_targets
 SET last_scan_at=now(),last_job_id=$4
 WHERE config_hash=$1 AND asn_id=$2::uuid AND cidr=$3::cidr`, configHash, target.asnID, target.cidr, job.ID); err != nil {
			log.Printf("更新 ASN 相邻前缀进度失败 asn=%d cidr=%s job=%s: %v", target.asnNumber, target.cidr, job.ID, err)
		}
	}
	log.Printf("已排队 ASN 地区测试 asn=AS%d country=%s cidr=%s total=%d kind=%s job=%s", target.asnNumber, target.country, target.cidr, job.Total, kind, job.ID)
	return nil
}

func (a *app) updateASNSeedStats(ctx context.Context, job scanJob) error {
	if job.ConfigHash == "" || job.Input.ASNID == "" || len(job.CIDRs) != 1 {
		return nil
	}
	attempts := len(job.Results)
	successes := 0
	for _, result := range job.Results {
		if result.Status == "success" {
			successes++
		}
	}
	_, err := a.db.Exec(ctx, `UPDATE asn_region_scan_seed_targets
 SET attempts=attempts+$4,successes=successes+$5,
  last_scan_at=COALESCE($6,last_scan_at),last_job_id=$7
 WHERE config_hash=$1 AND asn_id=$2::uuid AND cidr=$3::cidr`,
		job.ConfigHash, job.Input.ASNID, job.CIDRs[0], attempts, successes, job.FinishedAt, job.ID)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(ctx, `UPDATE asn_region_scan_neighbor_targets
 SET attempts=attempts+$4,successes=successes+$5,
  last_scan_at=COALESCE($6,last_scan_at),last_job_id=$7
 WHERE config_hash=$1 AND asn_id=$2::uuid AND cidr=$3::cidr`,
		job.ConfigHash, job.Input.ASNID, job.CIDRs[0], attempts, successes, job.FinishedAt, job.ID)
	return err
}

func (a *app) asnRegionScanNode(ctx context.Context) (id, name, share string, err error) {
	rows, err := a.db.Query(ctx, `SELECT id::text,name,share_uri FROM nodes
 WHERE enabled AND share_uri<>'' ORDER BY created_at,id`)
	if err != nil {
		return "", "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID, nodeName, raw string
		if scanErr := rows.Scan(&nodeID, &nodeName, &raw); scanErr != nil {
			return "", "", "", scanErr
		}
		if nodeConnectivityProtocol(raw) != connectivityProtocol {
			continue
		}
		if _, _, parseErr := parseShare(raw); parseErr != nil {
			continue
		}
		return nodeID, nodeName, raw, nil
	}
	if err = rows.Err(); err != nil {
		return "", "", "", err
	}
	return "", "", "", nil
}
