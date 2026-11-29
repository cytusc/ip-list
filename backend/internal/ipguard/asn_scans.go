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
	ticker := time.NewTicker(2 * time.Minute)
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
	active, err := a.hasActiveASNRegionScan(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("检查 ASN 地区测试队列失败: %v", err)
		}
		return
	}
	if active {
		return
	}
	if err := a.launchNextASNRegionScan(ctx); err != nil && ctx.Err() == nil {
		log.Printf("创建 ASN 地区测试任务失败: %v", err)
	}
}

func (a *app) hasActiveASNRegionScan(ctx context.Context) (bool, error) {
	var active bool
	err := a.db.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM engine_jobs WHERE kind='node_scan' AND status IN ('pending','running'))
 OR EXISTS(SELECT 1 FROM node_scan_rounds WHERE status IN ('queued','running')
   AND updated_at > now()-interval '3 minutes')`).Scan(&active)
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

func (a *app) launchNextASNRegionScan(ctx context.Context) error {
	var asnID string
	var asnNumber int64
	var countries []string
	err := a.db.QueryRow(ctx, `SELECT a.id::text,a.asn_number,a.region_countries
 FROM asns a
 JOIN asn_region_scan_chunks c ON c.asn_id=a.id AND c.country=ANY(a.region_countries)
 WHERE cardinality(a.region_countries)>0
 GROUP BY a.id,a.asn_number,a.region_countries
 ORDER BY (count(c.last_scan_at)::float/count(*)) ASC,
  min(c.last_scan_at) NULLS FIRST,
  a.asn_number
 LIMIT 1`).Scan(&asnID, &asnNumber, &countries)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var cidr, country string
	err = a.db.QueryRow(ctx, `SELECT cidr::text,country FROM asn_region_scan_chunks
 WHERE asn_id=$1::uuid AND country=ANY($2::text[])
 ORDER BY last_scan_at NULLS FIRST,cidr LIMIT 1`, asnID, countries).Scan(&cidr, &country)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	nodeID, nodeName, share, err := a.asnRegionScanNode(ctx)
	if err != nil {
		return err
	}
	if share == "" {
		return errors.New("没有可用的 gRPC 连通性测试节点")
	}

	userID := "system"
	_ = a.db.QueryRow(ctx, `SELECT id::text FROM users ORDER BY created_at,id LIMIT 1`).Scan(&userID)

	idBytes := make([]byte, 16)
	if _, err = rand.Read(idBytes); err != nil {
		return err
	}
	jobID := hex.EncodeToString(idBytes)
	now := time.Now().UTC()
	job := scanJob{
		ID:        jobID,
		Input:     scanInput{NodeID: nodeID, CIDRs: []string{cidr}, URL: asnRegionScanURL, Timeout: 5000, Concurrency: defaultNodeScanConcurrency, Source: "asn_region", ASNID: asnID, ASNNumber: asnNumber, Country: country, PingFirst: true},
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
		CIDRs:     []string{cidr},
		Total:     cidrAddressCount(cidr),
		Results:   []scanResult{},
	}
	if err = a.persistScan(ctx, &job); err != nil {
		return err
	}
	if err = a.enqueueEngineJob(ctx, job.ID, "node_scan"); err != nil {
		a.discardScanRecord(ctx, job.ID)
		_, _ = a.db.Exec(ctx, "DELETE FROM engine_jobs WHERE job_id=$1", job.ID)
		return err
	}
	if _, err = a.db.Exec(ctx, `UPDATE asn_region_scan_chunks
 SET last_scan_at=now(),last_job_id=$2 WHERE asn_id=$1::uuid AND cidr=$3::cidr`, asnID, job.ID, cidr); err != nil {
		log.Printf("更新 ASN 地区分片进度失败 asn=%d cidr=%s job=%s: %v", asnNumber, cidr, job.ID, err)
	}
	log.Printf("已排队 ASN 地区测试 asn=AS%d country=%s cidr=%s total=%d job=%s", asnNumber, country, cidr, job.Total, job.ID)
	return nil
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
