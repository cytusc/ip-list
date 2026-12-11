package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Cloudflare's DNS API stores each A/AAAA value as a separate record. The
// worker's plan model treats one name/type as one record set, so reads are
// aggregated and writes are reconciled record-by-record.
type cloudflareDNS struct {
	client *http.Client
	base   string
	token  string
	email  string
	key    string
}

type cloudflareZone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type cloudflareDNSRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Content    string `json:"content"`
	TTL        int32  `json:"ttl"`
	Proxied    bool   `json:"proxied"`
	ModifiedOn string `json:"modified_on"`
}

func cloudflareCredentialsReady() bool {
	if os.Getenv("CLOUDFLARE_API_TOKEN") != "" {
		return true
	}
	return os.Getenv("CLOUDFLARE_API_KEY") != "" && os.Getenv("CLOUDFLARE_EMAIL") != ""
}

func newCloudflareDNS() (dnsProvider, error) {
	token := os.Getenv("CLOUDFLARE_API_TOKEN")
	email := os.Getenv("CLOUDFLARE_EMAIL")
	key := os.Getenv("CLOUDFLARE_API_KEY")
	if token == "" && (email == "" || key == "") {
		return nil, fmt.Errorf("请在 Go 服务配置 CLOUDFLARE_API_TOKEN，或同时配置 CLOUDFLARE_EMAIL 和 CLOUDFLARE_API_KEY 并重启")
	}
	return &cloudflareDNS{
		client: &http.Client{Timeout: 15 * time.Second},
		base:   strings.TrimRight(env("CLOUDFLARE_API_BASE", "https://api.cloudflare.com/client/v4"), "/"),
		token:  token,
		email:  email,
		key:    key,
	}, nil
}

type cloudflareEnvelope struct {
	Success    bool                  `json:"success"`
	Errors     []cloudflareErr       `json:"errors"`
	Result     json.RawMessage       `json:"result"`
	ResultInfo *cloudflarePagination `json:"result_info"`
}

type cloudflarePagination struct {
	Page       int  `json:"page"`
	TotalPages int  `json:"total_pages"`
	TotalCount *int `json:"total_count"`
}

type cloudflareErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *cloudflareDNS) do(ctx context.Context, method, path string, body any, out any, pageInfo ...*cloudflarePagination) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("Cloudflare 请求编码失败：%w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return fmt.Errorf("Cloudflare 请求创建失败：%w", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else {
		req.Header.Set("X-Auth-Email", c.email)
		req.Header.Set("X-Auth-Key", c.key)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("Cloudflare 请求失败：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("Cloudflare 响应读取失败：%w", err)
	}
	var envelope cloudflareEnvelope
	if err = json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("Cloudflare 响应格式无效（HTTP %d）", resp.StatusCode)
	}
	if !envelope.Success || resp.StatusCode >= 400 {
		detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if len(envelope.Errors) > 0 {
			parts := make([]string, 0, len(envelope.Errors))
			for _, item := range envelope.Errors {
				parts = append(parts, fmt.Sprintf("%d %s", item.Code, item.Message))
			}
			detail = strings.Join(parts, "; ")
		}
		return fmt.Errorf("Cloudflare API 错误：%s", detail)
	}
	if out != nil {
		if err = json.Unmarshal(envelope.Result, out); err != nil {
			return fmt.Errorf("Cloudflare 响应解析失败：%w", err)
		}
	}
	if len(pageInfo) > 0 && envelope.ResultInfo != nil {
		*pageInfo[0] = *envelope.ResultInfo
	}
	return nil
}

func (c *cloudflareDNS) zones(ctx context.Context, name string) ([]cloudflareZone, error) {
	q := url.Values{}
	q.Set("name", name)
	q.Set("per_page", "50")
	var zones []cloudflareZone
	if err := c.do(ctx, http.MethodGet, "/zones?"+q.Encode(), nil, &zones); err != nil {
		return nil, err
	}
	return zones, nil
}

// Zone accepts either the exact Cloudflare zone or a subdomain namespace such
// as dns.example.com; in the latter case the nearest active parent zone is used.
func (c *cloudflareDNS) Zone(ctx context.Context, domain string) (string, error) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	labels := strings.Split(domain, ".")
	for i := 0; i < len(labels)-1; i++ {
		candidate := strings.Join(labels[i:], ".")
		zones, err := c.zones(ctx, candidate)
		if err != nil {
			return "", err
		}
		found := ""
		for _, zone := range zones {
			if !strings.EqualFold(strings.TrimSuffix(zone.Name, "."), candidate) {
				continue
			}
			if zone.Status != "active" {
				return "", fmt.Errorf("Cloudflare 托管域名 %s 状态不是 active", candidate)
			}
			if found != "" {
				return "", fmt.Errorf("存在多个同名 Cloudflare 托管域名")
			}
			found = zone.ID
		}
		if found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("Cloudflare 账号下未找到公网托管域名 %s", domain)
}

func (c *cloudflareDNS) listRecords(ctx context.Context, zone string, exactName ...string) ([]cloudflareDNSRecord, error) {
	all := []cloudflareDNSRecord{}
	for page := 1; page <= 100; page++ {
		q := url.Values{}
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		if len(exactName) > 0 {
			q.Set("name", exactName[0]) // include other types: a concurrent CNAME/NS is a blocker
		}
		var items []cloudflareDNSRecord
		var info cloudflarePagination
		if err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone)+"/dns_records?"+q.Encode(), nil, &items, &info); err != nil {
			return nil, fmt.Errorf("查询 Cloudflare 解析失败：%w", err)
		}
		if items == nil || (info.Page != 0 && info.Page != page) || info.TotalPages > 100 ||
			(info.TotalPages != 0 && (page > info.TotalPages || (page < info.TotalPages && len(items) == 0))) {
			return nil, fmt.Errorf("Cloudflare 记录列表不完整")
		}
		all = append(all, items...)
		final := len(items) < 100
		if info.TotalPages > 0 {
			final = page == info.TotalPages
		}
		if final {
			if info.TotalCount != nil && *info.TotalCount != len(all) {
				return nil, fmt.Errorf("Cloudflare 回读记录总数不符")
			}
			return all, nil
		}
	}
	return nil, fmt.Errorf("Cloudflare 解析记录数量超过安全查询上限")
}

// cloudflareRemoteRecords collapses multiple A/AAAA records with the same
// name/type into one record set. CNAMEs stay separate so conflicts are visible.
func cloudflareRemoteRecords(items []cloudflareDNSRecord) []dnsRemoteRecord {
	result := []dnsRemoteRecord{}
	groups := map[string]*dnsRemoteRecord{}
	for _, item := range items {
		name := strings.ToLower(strings.TrimSuffix(item.Name, "."))
		switch strings.ToUpper(item.Type) {
		case "A", "AAAA":
			key := name + "/" + strings.ToUpper(item.Type)
			group, ok := groups[key]
			if !ok {
				group = &dnsRemoteRecord{ID: item.ID, Name: name, Type: strings.ToUpper(item.Type), Line: "default_view", Status: "ACTIVE", TTL: item.TTL, Values: []string{}}
				groups[key] = group
			}
			group.unsafeCarry = group.unsafeCarry || item.Proxied || item.TTL != group.TTL
			group.Values = append(group.Values, item.Content)
			if item.TTL < group.TTL {
				group.TTL = item.TTL
			}
		case "CNAME":
			result = append(result, dnsRemoteRecord{ID: item.ID, Name: name, Type: "CNAME", Line: "default_view", Status: "ACTIVE", TTL: item.TTL, Values: []string{item.Content}})
		}
	}
	for _, group := range groups {
		sort.Strings(group.Values)
		result = append(result, *group)
	}
	sort.Slice(result, func(i, j int) bool {
		return dnsRecordKey(result[i].Name, result[i].Type) < dnsRecordKey(result[j].Name, result[j].Type)
	})
	return result
}

func (c *cloudflareDNS) Records(ctx context.Context, zone string) ([]dnsRemoteRecord, error) {
	items, err := c.listRecords(ctx, zone)
	if err != nil {
		return nil, err
	}
	return cloudflareRemoteRecords(items), nil
}

func (c *cloudflareDNS) deleteRecord(ctx context.Context, zone, id string) error {
	var deleted struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zone)+"/dns_records/"+url.PathEscape(id), nil, &deleted); err != nil {
		return err
	}
	if deleted.ID != id {
		return fmt.Errorf("Cloudflare 删除记录 ID 未确认")
	}
	return nil
}

// DNS sync never retires the last known answer to make room for a replacement.
// Scope comparisons are per zone, exact FQDN and address family. A record ID
// from an earlier read alone is not sufficient evidence for a deletion.
func cfName(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

func cfAddress(kind, value string) (string, error) {
	ip, err := netip.ParseAddr(value)
	if err != nil || ip.Zone() != "" || ip.Is4In6() || !(kind == "A" && ip.Is4() || kind == "AAAA" && ip.Is6()) {
		return "", fmt.Errorf("Cloudflare %s 记录地址无效", kind)
	}
	return ip.String(), nil
}

func (c *cloudflareDNS) scope(ctx context.Context, zone, name, kind string) (map[string]cloudflareDNSRecord, error) {
	items, err := c.listRecords(ctx, zone, name)
	if err != nil {
		return nil, err
	}
	records := map[string]cloudflareDNSRecord{}
	for _, item := range items {
		item.Name, item.Type = cfName(item.Name), strings.ToUpper(item.Type)
		if item.Name != name {
			continue
		}
		if item.Type == "CNAME" || item.Type == "NS" {
			return nil, fmt.Errorf("Cloudflare 同名 %s 记录冲突，请重新核对", item.Type)
		}
		if item.Type != kind {
			continue
		}
		if item.ID == "" || records[item.ID].ID != "" {
			return nil, fmt.Errorf("Cloudflare 记录 ID 缺失或重复")
		}
		item.Content, err = cfAddress(kind, item.Content)
		if err != nil {
			return nil, err
		}
		records[item.ID] = item
	}
	return records, nil
}

// A provider's successful write response does not guarantee a complete new answer set.
// Verify all desired records AND the identities/versions of every remaining removal candidate.
func (c *cloudflareDNS) verifyScope(ctx context.Context, zone, name, kind string, expected map[string]cloudflareDNSRecord) error {
	actual, err := c.scope(ctx, zone, name, kind)
	if err != nil {
		return err
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("Cloudflare 回读记录数已变化，请重新核对")
	}
	for id, want := range expected {
		got, ok := actual[id]
		if !ok || got.Name != want.Name || got.Type != want.Type || got.Content != want.Content ||
			got.TTL != want.TTL || got.Proxied != want.Proxied || (want.ModifiedOn != "" && got.ModifiedOn != want.ModifiedOn) {
			return fmt.Errorf("Cloudflare 回读未确认新旧记录，停止清理，请重新核对")
		}
	}
	return nil
}

func (c *cloudflareDNS) Apply(ctx context.Context, zone string, r dnsPlanRecord, ttl int32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, kind := cfName(r.Name), r.Type
	if (r.Action != "create" && r.Action != "update") || (kind != "A" && kind != "AAAA") ||
		name == "" || zone == "" || (r.Line != "" && r.Line != "default_view") || len(r.Desired) == 0 {
		return fmt.Errorf("Cloudflare 只允许为默认线路更新非空的 A/AAAA 记录集；不清空旧解析")
	}
	desired := map[string]bool{}
	for _, v := range r.Desired {
		addr, err := cfAddress(kind, v)
		if err != nil {
			return err
		}
		desired[addr] = true
	}
	expected, err := c.scope(ctx, zone, name, kind)
	if err != nil {
		return err
	}
	byContent := map[string][]string{}
	current := make([]string, 0, len(expected))
	for id, record := range expected {
		// Recheck the raw cloud records before the first write as the grouped
		// preview may now be stale. No PATCH or duplicate cleanup is allowed
		// as a side effect of carrying forward an unverified address.
		if len(r.RetainedIPs) != 0 && (record.Proxied || record.TTL != ttl || len(byContent[record.Content]) != 0) {
			return fmt.Errorf("Cloudflare 现有记录无法原样保留，请重新预览")
		}
		byContent[record.Content] = append(byContent[record.Content], id)
		current = append(current, record.Content)
	}
	planned := make([]string, 0, len(r.Current))
	for _, v := range r.Current {
		addr, err := cfAddress(kind, v)
		if err != nil {
			return err
		}
		planned = append(planned, addr)
	}
	sort.Strings(current)
	sort.Strings(planned)
	if !slices.Equal(current, planned) || (r.Action == "create" && len(current) != 0) {
		return fmt.Errorf("Cloudflare 当前记录与计划不符，请重新预览")
	}
	if len(r.RetainedIPs) != 0 {
		for addr := range byContent {
			if !desired[addr] {
				return fmt.Errorf("Cloudflare 受保护的增补计划不能移除现有地址")
			}
		}
	}
	path := "/zones/" + url.PathEscape(zone) + "/dns_records"
	// Duplicate desired IPs are sent only once. Prefer an existing record already
	// carrying the requested settings; keep the choice stable across retries.
	var keys, retire, adjust []string
	for addr := range desired {
		keys = append(keys, addr)
	}
	sort.Strings(keys)
	for _, addr := range keys {
		ids := byContent[addr]
		if len(ids) == 0 {
			body := map[string]any{"type": kind, "name": name, "content": addr, "ttl": ttl, "proxied": false}
			var created cloudflareDNSRecord
			if err := c.do(ctx, http.MethodPost, path, body, &created); err != nil {
				return err
			}
			if created.ID == "" || expected[created.ID].ID != "" {
				return fmt.Errorf("Cloudflare 新增记录 ID 未确认")
			}
			expected[created.ID] = cloudflareDNSRecord{ID: created.ID, Name: name, Type: kind, Content: addr, TTL: ttl, ModifiedOn: created.ModifiedOn}
			continue
		}
		sort.Strings(ids)
		keeper := ids[0]
		for _, id := range ids {
			if rec := expected[id]; rec.TTL == ttl && !rec.Proxied {
				keeper = id
				break
			}
		}
		for _, id := range ids {
			if id != keeper {
				retire = append(retire, id)
			}
		}
		if rec := expected[keeper]; rec.TTL != ttl || rec.Proxied {
			adjust = append(adjust, keeper)
		}
	}
	for value, ids := range byContent {
		if !desired[value] {
			retire = append(retire, ids...)
		}
	}
	sort.Strings(retire)
	for _, id := range adjust {
		if err := c.verifyScope(ctx, zone, name, kind, expected); err != nil {
			return err
		}
		// Patch only controlled flags; never replace third-party comments/settings or change content.
		var updated cloudflareDNSRecord
		if err := c.do(ctx, http.MethodPatch, path+"/"+url.PathEscape(id), map[string]any{"ttl": ttl, "proxied": false}, &updated); err != nil {
			return err
		}
		if updated.ID != id {
			return fmt.Errorf("Cloudflare 更新记录 ID 未确认")
		}
		rec := expected[id]
		rec.TTL, rec.Proxied, rec.ModifiedOn = ttl, false, updated.ModifiedOn
		expected[id] = rec
	}
	// Read back before each destructive request. Losing any desired value, or
	// a concurrent change to the same scope, fences the remaining deletions.
	for _, id := range retire {
		if err := c.verifyScope(ctx, zone, name, kind, expected); err != nil {
			return err
		}
		if err := c.deleteRecord(ctx, zone, id); err != nil {
			return err
		}
		delete(expected, id)
	}
	// A persisted success must reflect the final provider state (also for create-only writes).
	return c.verifyScope(ctx, zone, name, kind, expected)
}
