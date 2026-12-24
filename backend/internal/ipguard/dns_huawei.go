package ipguard

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/huaweicloud/huaweicloud-sdk-go-v3/core/auth/basic"
	"github.com/huaweicloud/huaweicloud-sdk-go-v3/core/config"
	dns "github.com/huaweicloud/huaweicloud-sdk-go-v3/services/dns/v2"
	"github.com/huaweicloud/huaweicloud-sdk-go-v3/services/dns/v2/model"
	"github.com/huaweicloud/huaweicloud-sdk-go-v3/services/dns/v2/region"
	"golang.org/x/text/language"
)

type dnsRemoteRecord struct {
	ID, Name, Type, Line, Status string
	TTL                          int32
	Values                       []string
	unsafeCarry                  bool // provider metadata cannot be preserved by an ordinary membership update
}

type dnsProvider interface {
	Zone(context.Context, string) (string, error)
	Records(context.Context, string) ([]dnsRemoteRecord, error)
	Apply(context.Context, string, dnsPlanRecord, int32) error
}

type huaweiDNS struct{ client *dns.DnsClient }

func huaweiCredentialsReady() bool {
	return os.Getenv("HUAWEICLOUD_SDK_AK") != "" && os.Getenv("HUAWEICLOUD_SDK_SK") != ""
}
func newHuaweiDNS() (dnsProvider, error) {
	if !huaweiCredentialsReady() {
		return nil, fmt.Errorf("请在 Go 服务配置 HUAWEICLOUD_SDK_AK 和 HUAWEICLOUD_SDK_SK 并重启")
	}
	r, err := region.SafeValueOf(env("HUAWEICLOUD_DNS_REGION", "cn-north-4"))
	if err != nil {
		return nil, fmt.Errorf("华为云 DNS 区域配置无效")
	}
	auth, err := basic.NewCredentialsBuilder().WithAk(os.Getenv("HUAWEICLOUD_SDK_AK")).WithSk(os.Getenv("HUAWEICLOUD_SDK_SK")).WithProjectId(os.Getenv("HUAWEICLOUD_PROJECT_ID")).SafeBuild()
	if err != nil {
		return nil, fmt.Errorf("华为云凭据配置无效")
	}
	client, err := dns.DnsClientBuilder().WithRegion(r).WithCredential(auth).WithHttpConfig(config.DefaultHttpConfig().WithTimeout(8 * time.Second).WithRetries(0)).SafeBuild()
	if err != nil {
		return nil, fmt.Errorf("无法初始化华为云 DNS 客户端")
	}
	return &huaweiDNS{client: dns.NewDnsClient(client)}, nil
}
func ptrValue[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return
}

func (h *huaweiDNS) Zone(ctx context.Context, domain string) (string, error) {
	name := domain + "."
	equal := "equal"
	limit := int32(500)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	resp, err := h.client.ListPublicZones(&model.ListPublicZonesRequest{Name: &name, SearchMode: &equal, Limit: &limit})
	if err != nil {
		return "", fmt.Errorf("查询华为云托管域名失败：%w", err)
	}
	found := ""
	for _, z := range ptrValue(resp.Zones) {
		if strings.EqualFold(strings.TrimSuffix(ptrValue(z.Name), "."), domain) {
			if found != "" {
				return "", fmt.Errorf("存在多个同名托管域名")
			}
			found = ptrValue(z.Id)
			if ptrValue(z.Status) != "ACTIVE" {
				return "", fmt.Errorf("托管域名状态不是 ACTIVE")
			}
		}
	}
	if found == "" {
		return "", fmt.Errorf("华为云账号下未找到公网托管域名 %s", domain)
	}
	return found, nil
}
func (h *huaweiDNS) Records(ctx context.Context, zone string) ([]dnsRemoteRecord, error) {
	result := []dnsRemoteRecord{}
	limit := int32(500)
	offset := int32(0)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := h.client.ListRecordSetsWithLine(&model.ListRecordSetsWithLineRequest{ZoneId: &zone, Limit: &limit, Offset: &offset})
		if err != nil {
			return nil, fmt.Errorf("查询华为云解析失败：%w", err)
		}
		items := ptrValue(resp.Recordsets)
		for _, r := range items {
			if ptrValue(r.Type) != "A" && ptrValue(r.Type) != "CNAME" {
				continue
			}
			result = append(result, dnsRemoteRecord{ID: ptrValue(r.Id), Name: strings.ToLower(strings.TrimSuffix(ptrValue(r.Name), ".")), Type: ptrValue(r.Type), Line: ptrValue(r.Line), Status: ptrValue(r.Status), TTL: ptrValue(r.Ttl), Values: ptrValue(r.Records)})
		}
		if len(items) < int(limit) {
			return result, nil
		}
		offset += limit
		if offset > 100000 {
			return nil, fmt.Errorf("解析记录数量超过安全查询上限")
		}
	}
}
func (h *huaweiDNS) Apply(ctx context.Context, zone string, r dnsPlanRecord, ttl int32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Type != "A" {
		return fmt.Errorf("仅支持 A 记录")
	}
	for _, value := range r.Desired {
		if ip, err := netip.ParseAddr(value); err != nil || !ip.Is4() {
			return fmt.Errorf("仅支持 IPv4 地址")
		}
	}
	switch r.Action {
	case "create":
		line := r.Line
		if line == "" {
			line = "default_view"
		}
		_, err := h.client.CreateRecordSetWithLine(&model.CreateRecordSetWithLineRequest{ZoneId: zone, Body: &model.CreateRecordSetWithLineRequestBody{Name: r.Name + ".", Type: r.Type, Ttl: &ttl, Records: &r.Desired, Line: &line}})
		return err
	case "update":
		_, err := h.client.UpdateRecordSets(&model.UpdateRecordSetsRequest{ZoneId: zone, RecordsetId: r.ID, Body: &model.UpdateRecordSetsReq{Name: r.Name + ".", Type: r.Type, Ttl: &ttl, Records: &r.Desired}})
		return err
	case "delete":
		_, err := h.client.DeleteRecordSets(&model.DeleteRecordSetsRequest{ZoneId: zone, RecordsetId: r.ID})
		return err
	}
	return nil
}

const dnsNoReplacement = "本记录暂无健康替代 IP，保留全部原解析，等待恢复或人工核查"
const dnsProtectedRecord = "保留原解析："

// Desired contains only eligible selections on entry. A newly confirmed IP may
// join a partially revalidated record; retain-only values come exclusively from
// this same ACTIVE RRset, and never feed ranking, fallback or another line.
func dnsProtectPublishedIPs(r *dnsPlanRecord, c dnsConfig, existing []dnsRemoteRecord, bad dnsBadAddresses) {
	limit := min(c.MaxIPs, dnsMaxAnswerIPs)
	if r.Type != "A" || r.Action != "update" || len(r.Desired) == 0 || len(r.Desired) >= limit || len(existing) != 1 {
		return
	}
	hold := func(why string) {
		r.Action, r.Reason, r.RetainedIPs = "hold", dnsProtectedRecord+why, nil
		r.Desired = slices.Clone(r.Current)
	}
	var keep []string
	removedBad := false
	website := r.Name == "url."+c.Domain
	for _, old := range r.Current {
		if slices.Contains(r.Desired, old) {
			continue
		}
		if bad[dnsBadIP{website, old}] {
			removedBad = true
		} else {
			keep = append(keep, old)
		}
	}
	if len(keep) == 0 {
		if removedBad {
			r.Reason = strings.TrimPrefix(r.Reason+"；拟移出的地址均有黑名单、证书失败或持续 HTTPS 失败的明确依据", "；")
		}
		return
	}
	if existing[0].TTL != c.TTL || existing[0].unsafeCarry {
		hold("增补时不能保持现有记录的 TTL 或代理设置")
		return
	}
	// Do not use an update to normalize duplicate, private or malformed
	// cloud records that were never admitted by this worker.
	for i, value := range r.Current { // sorted by dnsBuildLinePlan
		ip, err := netip.ParseAddr(value)
		if err != nil || !ip.Is4() || !publicMetadataPrefix(netip.PrefixFrom(ip, 32)) || (i > 0 && value == r.Current[i-1]) {
			hold("已有地址不是唯一的公网 IPv4，需人工核对")
			return
		}
	}
	// Healthy candidates take priority and fill the record first; old addresses
	// without current evidence only occupy the remaining capacity. This keeps
	// an explicitly failed address from pinning the whole record, while still
	// retaining as many unconfirmed published addresses as the limit allows.
	n := len(r.Desired)
	if room := limit - n; len(keep) > room {
		keep = keep[:room]
	}
	merged := append(slices.Clone(r.Desired), keep...)
	sort.Strings(merged)
	if slices.Equal(merged, r.Current) {
		hold(fmt.Sprintf("%d 个 IP 已合格，另 %d 个旧 IP 未确认失效，没有可安全变更的地址", n, len(keep)))
		return
	}
	r.Desired, r.RetainedIPs = merged, keep
	r.Reason = strings.TrimPrefix(r.Reason+fmt.Sprintf("；本轮 %d 个合格 IP；另保留 %d 个未确认失效的旧 IP（不计入合格数）", n, len(keep)), "；")
	if removedBad {
		r.Reason = strings.TrimPrefix(r.Reason+"；拟移出的地址均有黑名单、证书失败或持续 HTTPS 失败的明确依据", "；")
	}
}

func dnsSelectHuaweiLatency(items []dnsCandidate) {
	var websites []dnsCandidate
	var indexes []int
	for index, item := range items {
		if item.Pool == "cf" {
			websites = append(websites, item)
			indexes = append(indexes, index)
		}
	}
	dnsSelectLatency(websites)
	for index, item := range websites {
		items[indexes[index]] = item
	}
}

// Manage country names and the optional website name on the default line.
// Existing country records are adopted; weighted duplicates or CNAME conflicts are blocked.
func dnsBuildPlan(c dnsConfig, candidates []dnsCandidate, remote []dnsRemoteRecord, _ map[string]bool, uncertain bool, extra ...dnsBadAddresses) []dnsPlanRecord {
	return dnsBuildLinePlan(c, dnsDesired(c, candidates), remote, uncertain, "default_view", dnsExplicitFailures(c, candidates, extra))
}

func dnsBuildHuaweiPlan(c dnsConfig, candidates []dnsCandidate, remote []dnsRemoteRecord, uncertain bool, extra ...dnsBadAddresses) []dnsPlanRecord {
	bad := dnsExplicitFailures(c, candidates, extra)
	result := []dnsPlanRecord{}
	var defaults []dnsCandidate
	rechecking := map[string]string{}
	for _, item := range candidates {
		if item.Line == "default_view" && item.State == "healthy" {
			defaults = append(defaults, item)
		}
		if item.Pool != "cf" && item.Line == "default_view" && item.State == dnsProxyRechecking {
			rechecking[item.IP] = dnsCountry(item.Country) + "." + c.Domain
		}
	}
	localT1 := dnsDesiredGroups(c, defaults) // no synthetic SG fallback: this must be same-region T1
	for _, line := range []string{"default_view", "Dianxin", "Liantong"} {
		items := []dnsCandidate{}
		for _, item := range candidates {
			if item.Line == line {
				items = append(items, item)
			}
		}
		lineDesired := dnsDesiredForLine(c, items, line)
		fallbacks := map[string]dnsPlanRecord{}
		for _, country := range []string{"hk", "jp"} {
			key := dnsRecordKey(country+"."+c.Domain, "A")
			fallbacks[country] = lineDesired[key]
			if len(fallbacks[country].Desired) == 0 {
				fallbacks[country] = localT1[key]
			}
		}
		if line != "default_view" {
			for _, record := range remote {
				key := dnsRecordKey(record.Name, record.Type)
				if replacement, ok := localT1[key]; ok && record.Line == line && len(lineDesired[key].Desired) == 0 {
					replacement.Reason = "本运营商暂无合格 T2，使用已通过代理检测的 T1 兜底"
					lineDesired[key] = replacement
				}
			}
		}
		plan := dnsBuildLinePlan(c, lineDesired, remote, uncertain, line, bad, fallbacks)
		for i := range plan {
			record := &plan[i]
			if !record.regionalFallback || record.Action != "update" {
				continue
			}
			for _, ip := range record.Current {
				if rechecking[ip] == record.Name {
					// These are retain-only addresses, not healthy replacements.
					// Never rewrite a partial/oversize RRset containing only
					// rechecking members, even if another old member is bad.
					record.Action = "hold"
					record.RetainedIPs = nil
					record.Desired = append([]string{}, record.Current...)
					record.Reason = "本地 T1 等待代理复查，保留整组原解析，不切到外区"
					break
				}
			}
		}
		result = append(result, plan...)
	}
	return result
}

func dnsBuildLinePlan(c dnsConfig, desired map[string]dnsPlanRecord, remote []dnsRemoteRecord, uncertain bool, line string, bad dnsBadAddresses, huaweiFallback ...map[string]dnsPlanRecord) []dnsPlanRecord {
	hongKong := desired[dnsRecordKey("hk."+c.Domain, "A")]
	japan := desired[dnsRecordKey("jp."+c.Domain, "A")]
	byKey := map[string][]dnsRemoteRecord{}
	cnames := map[string]bool{}
	for _, r := range remote {
		if r.Type == "CNAME" {
			cnames[r.Name] = true
		}
		if r.Line != line {
			continue
		}
		prefix, ok := strings.CutSuffix(r.Name, "."+c.Domain)
		if !ok || (dnsCountry(prefix) == "" && !(c.WebsiteEnabled && prefix == "url")) || r.Type != "A" {
			continue
		}
		key := dnsRecordKey(r.Name, r.Type)
		byKey[key] = append(byKey[key], r)
		if _, ok := desired[key]; !ok {
			if len(huaweiFallback) > 0 && r.Type == "A" && dnsCountry(prefix) != "" {
				for _, country := range []string{"hk", "jp"} {
					if source := huaweiFallback[0][country]; len(source.Desired) > 0 {
						desired[key] = dnsFallbackRecord(r.Name, prefix, source)
						record := desired[key]
						record.Reason = fmt.Sprintf("本地区暂无合格 IP，使用 %s 合格 IP 兜底", source.Country)
						desired[key] = record
						break
					}
				}
				if _, ok := desired[key]; ok {
					continue
				}
			}
			if region, err := language.ParseRegion(strings.ToUpper(prefix)); len(huaweiFallback) == 0 && line == "default_view" && err == nil && r.Type == "A" && dnsCountry(prefix) != "" {
				source := hongKong
				if language.MustParseRegion("019").Contains(region) {
					source = japan
				}
				if len(source.Desired) > 0 {
					desired[key] = dnsFallbackRecord(r.Name, prefix, source)
					continue
				}
			}
			desired[key] = dnsPlanRecord{Name: r.Name, Type: r.Type, Country: strings.ToUpper(prefix), Desired: []string{}, Current: []string{}}
		}
	}
	result := []dnsPlanRecord{}
	for key, r := range desired {
		r.Line = line
		existing := byKey[key]
		if len(existing) > 0 {
			r.ID = existing[0].ID
			for _, old := range existing {
				r.Current = append(r.Current, old.Values...)
			}
			sort.Strings(r.Current)
		}
		sort.Strings(r.Desired)
		switch {
		case uncertain:
			r.Action = "hold"
			r.Desired = append([]string{}, r.Current...)
			r.Reason = dnsMonitorUnavailable
		case len(existing) > 1 || cnames[r.Name]:
			r.Action = "hold"
			r.Reason = "存在同线路多条权重记录或 CNAME 冲突，请先手动整理"
		case len(existing) > 0 && existing[0].Status != "ACTIVE":
			r.Action = "hold"
			r.Reason = "云端记录不是正常状态，暂不修改"
		case len(r.Desired) == 0:
			r.Action = "hold"
			r.Desired = append([]string{}, r.Current...)
			r.Reason = dnsNoReplacement
		case len(existing) == 0:
			r.Action = "create"
		case strings.Join(r.Current, ",") == strings.Join(r.Desired, ",") && existing[0].TTL == c.TTL:
			r.Action = "unchanged"
		default:
			r.Action = "update"
		}
		dnsProtectPublishedIPs(&r, c, existing, bad)
		result = append(result, r)
	}
	sort.Slice(result, func(i, j int) bool {
		return dnsRecordKey(result[i].Name, result[i].Type) < dnsRecordKey(result[j].Name, result[j].Type)
	})
	return result
}

// Compare only this name/type on the managed line, plus conflicting CNAMEs.
func dnsSameRemote(before, after []dnsRemoteRecord, name, kind string, lines ...string) bool {
	line := "default_view"
	if len(lines) > 0 && lines[0] != "" {
		line = lines[0]
	}
	snapshot := func(records []dnsRemoteRecord) []dnsRemoteRecord {
		result := []dnsRemoteRecord{}
		for _, r := range records {
			if r.Name != name || !(r.Type == "CNAME" || (r.Type == kind && r.Line == line)) {
				continue
			}
			r.Values = append([]string{}, r.Values...)
			sort.Strings(r.Values)
			result = append(result, r)
		}
		sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
		return result
	}
	return reflect.DeepEqual(snapshot(before), snapshot(after))
}
