package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     int32  `json:"ttl"`
	Proxied bool   `json:"proxied"`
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
	Success bool            `json:"success"`
	Errors  []cloudflareErr `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

type cloudflareErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *cloudflareDNS) do(ctx context.Context, method, path string, body any, out any) error {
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

func (c *cloudflareDNS) listRecords(ctx context.Context, zone string) ([]cloudflareDNSRecord, error) {
	all := []cloudflareDNSRecord{}
	for page := 1; page <= 100; page++ {
		q := url.Values{}
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		var items []cloudflareDNSRecord
		if err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone)+"/dns_records?"+q.Encode(), nil, &items); err != nil {
			return nil, fmt.Errorf("查询 Cloudflare 解析失败：%w", err)
		}
		all = append(all, items...)
		if len(items) < 100 {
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
	return c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zone)+"/dns_records/"+url.PathEscape(id), nil, nil)
}

func (c *cloudflareDNS) deleteName(ctx context.Context, zone, name, kind string) error {
	items, err := c.listRecords(ctx, zone)
	if err != nil {
		return err
	}
	for _, item := range items {
		if strings.EqualFold(strings.TrimSuffix(item.Name, "."), name) && strings.EqualFold(item.Type, kind) {
			if err := c.deleteRecord(ctx, zone, item.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *cloudflareDNS) Apply(ctx context.Context, zone string, r dnsPlanRecord, ttl int32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Action == "delete" {
		return c.deleteName(ctx, zone, r.Name, r.Type)
	}
	if r.Type != "A" && r.Type != "AAAA" {
		return fmt.Errorf("Cloudflare 仅支持同步 A/AAAA 记录")
	}
	items, err := c.listRecords(ctx, zone)
	if err != nil {
		return err
	}
	existing := map[string][]cloudflareDNSRecord{}
	for _, item := range items {
		if strings.EqualFold(strings.TrimSuffix(item.Name, "."), r.Name) && strings.EqualFold(item.Type, r.Type) {
			existing[item.Content] = append(existing[item.Content], item)
		}
	}
	desired := map[string]bool{}
	for _, value := range r.Desired {
		desired[value] = true
	}
	for content, records := range existing {
		if !desired[content] {
			for _, record := range records {
				if err := c.deleteRecord(ctx, zone, record.ID); err != nil {
					return err
				}
			}
			continue
		}
		for _, extra := range records[1:] {
			if err := c.deleteRecord(ctx, zone, extra.ID); err != nil {
				return err
			}
		}
		keep := records[0]
		if keep.TTL == ttl && !keep.Proxied {
			continue
		}
		if err := c.do(ctx, http.MethodPut, "/zones/"+url.PathEscape(zone)+"/dns_records/"+url.PathEscape(keep.ID), map[string]any{
			"type": r.Type, "name": r.Name, "content": content, "ttl": ttl, "proxied": false,
		}, nil); err != nil {
			return err
		}
	}
	for _, value := range r.Desired {
		if len(existing[value]) > 0 {
			continue
		}
		if err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zone)+"/dns_records", map[string]any{
			"type": r.Type, "name": r.Name, "content": value, "ttl": ttl, "proxied": false,
		}, nil); err != nil {
			return err
		}
	}
	return nil
}
