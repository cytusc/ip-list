package ipguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/common/convert"
	C "github.com/metacubex/mihomo/constant"
)

// Use mihomo's share-link converter and transport implementations; never rewrite
// the whole URI when testing an IP, since SNI and HTTP Host must stay unchanged.
func parseShare(raw string) (map[string]any, *url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "vless" && u.Scheme != "trojan") || u.User == nil || u.Hostname() == "" || len(raw) > 8192 || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, nil, errors.New("请输入一条有效的 VLESS 或 Trojan 链接")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || (u.Scheme == "vless" && validate.Var(u.User.Username(), "uuid") != nil) || u.User.Username() == "" {
		return nil, nil, errors.New("链接需包含有效的凭据、服务器地址和端口")
	}
	if _, set := u.User.Password(); set || u.Path != "" {
		return nil, nil, errors.New("节点链接格式无效")
	}
	if strings.Contains(u.Hostname(), ":") {
		return nil, nil, errors.New("节点地址仅支持 IPv4 或域名")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, nil, errors.New("链接参数编码无效")
	}
	allowed := map[string]bool{"encryption": true, "security": true, "sni": true, "type": true, "path": true, "host": true, "mode": true, "alpn": true, "serviceName": true, "fp": true}
	if u.Scheme == "vless" {
		allowed["packetEncoding"] = true
	}
	for key, values := range q {
		if !allowed[key] || len(values) != 1 {
			return nil, nil, fmt.Errorf("暂不支持或重复的链接参数：%s", key)
		}
	}
	if enc := q.Get("encryption"); enc != "" && enc != "none" {
		return nil, nil, errors.New("目前支持 encryption=none 的 VLESS 节点")
	}
	switch q.Get("packetEncoding") {
	case "", "none", "packet", "xudp":
	default:
		return nil, nil, errors.New("VLESS packetEncoding 无效")
	}
	switch q.Get("security") {
	case "tls", "none", "":
	default:
		return nil, nil, errors.New("目前支持 TLS 或无 TLS 的 VLESS 节点")
	}
	switch q.Get("type") {
	case "httpupgrade", "xhttp", "grpc", "ws", "tcp", "":
	default:
		return nil, nil, errors.New("目前支持 HTTPUpgrade、XHTTP、gRPC、WS 和 TCP")
	}
	if q.Get("type") == "xhttp" {
		switch q.Get("mode") {
		case "", "auto", "packet-up", "stream-up", "stream-one":
		default:
			return nil, nil, errors.New("XHTTP mode 无效")
		}
	}
	if u.Scheme == "trojan" {
		if q.Get("security") == "none" {
			return nil, nil, errors.New("Trojan 节点必须启用 TLS")
		}
		switch q.Get("type") {
		case "", "tcp", "ws", "grpc":
		default:
			return nil, nil, errors.New("Trojan 目前支持 WS、gRPC 和 TCP")
		}
		q.Set("security", "tls")
	}
	// Set defaults before conversion so changing server never changes implicit SNI/Host.
	if q.Get("sni") == "" {
		sni := u.Hostname()
		if (q.Get("type") == "ws" || q.Get("type") == "httpupgrade") && q.Get("host") != "" {
			sni = q.Get("host")
		}
		q.Set("sni", sni)
	}
	if q.Get("host") == "" {
		host := u.Hostname()
		if q.Get("type") == "xhttp" || q.Get("type") == "grpc" {
			host = q.Get("sni")
		}
		q.Set("host", host)
	}
	if q.Get("type") == "grpc" && q.Get("host") != q.Get("sni") {
		return nil, nil, errors.New("当前内核的 gRPC Host 需与 SNI 一致")
	}
	normalized := *u
	normalized.RawQuery = q.Encode()
	configs, err := convert.ConvertsV2Ray([]byte(normalized.String()))
	if err != nil || len(configs) != 1 {
		return nil, nil, errors.New("无法解析该节点链接，请检查参数")
	}
	config := configs[0]
	if q.Get("type") == "grpc" {
		// Identify our probes; the kernel's grpc-go/1.36.0 default triggers CF DDoS false positives.
		config["grpc-opts"].(map[string]any)["grpc-user-agent"] = "ip-list/1.0"
	}
	if u.Scheme == "trojan" {
		// Mihomo uses implicit TLS and sni; Xray uses explicit TLS and servername.
		config["tls"] = true
		config["servername"] = q.Get("sni")
		if q.Get("type") == "ws" {
			opts := config["ws-opts"].(map[string]any)
			headers := opts["headers"].(map[string]any)
			headers["Host"] = q.Get("host")
		}
	}
	// v1.19.33's URI converter leaves network=httpupgrade, while the outbound
	// implements HTTPUpgrade via the WS transport flag. Normalize that mapping.
	if q.Get("type") == "httpupgrade" {
		config["network"] = "ws"
		opts, ok := config["ws-opts"].(map[string]any)
		if !ok {
			return nil, nil, errors.New("HTTPUpgrade 配置无效")
		}
		opts["v2ray-http-upgrade"] = true
	}
	config["name"] = "ipguard-probe" // Keep credentials and user labels out of kernel logs.
	if env("PROBE_KERNEL", "mihomo") == "xray" {
		return config, &normalized, nil
	}
	proxy, err := adapter.ParseProxy(config)
	if err != nil {
		return nil, nil, errors.New("mihomo 无法加载此节点，请检查传输参数")
	}
	_ = proxy.Close()
	return config, &normalized, nil
}

func expandPrefixes(cidrs []string) ([]netip.Addr, error) {
	seen := map[netip.Addr]bool{}
	ips := []netip.Addr{}
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || p != p.Masked() || !p.Addr().Is4() {
			return nil, errors.New("网段无效")
		}
		if p.Addr().BitLen()-p.Bits() > 12 {
			return nil, errors.New("单次最多测试 4096 个 IP，请将大网段拆分后选择")
		}
		for ip := p.Addr(); ip.IsValid() && p.Contains(ip); ip = ip.Next() {
			if !seen[ip] {
				seen[ip] = true
				ips = append(ips, ip)
			}
			if len(ips) > 4096 {
				return nil, errors.New("所选网段去重后超过 4096 个 IP，请减少选择")
			}
		}
	}
	if len(ips) == 0 {
		return nil, errors.New("请选择至少一个网段")
	}
	return ips, nil
}

// The template is parsed once per job and remains immutable. Mihomo decodes
// nested options into fresh structs/maps; only the top-level server is replaced.
func newProbe(template map[string]any, ip netip.Addr) (C.Proxy, error) {
	config := maps.Clone(template)
	config["server"] = ip.String()
	config["skip-cert-verify"] = false
	if iface := env("PROBE_INTERFACE", ""); iface != "" && config["interface-name"] == nil {
		config["interface-name"] = iface
	}
	return adapter.ParseProxy(config)
}

type GRPCProbeFactory func(netip.Addr) (C.Proxy, error)

func NewURLTestProbe(raw, iface string) (GRPCProbeFactory, error) {
	if !strings.HasPrefix(raw, "vmess://") {
		return NewVLESSGRPCProbe(raw, iface)
	}
	invalid := errors.New("优选测速需要有效的 VMess WS TLS 节点")
	if len(raw) > 8192 || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, invalid
	}
	configs, err := convert.ConvertsV2Ray([]byte(raw))
	if err != nil || len(configs) != 1 {
		return nil, invalid
	}
	template := configs[0]
	opts, _ := template["ws-opts"].(map[string]any)
	headers, _ := opts["headers"].(map[string]any)
	host, _ := headers["Host"].(string)
	path, _ := opts["path"].(string)
	port, err := strconv.Atoi(fmt.Sprint(template["port"]))
	if err != nil || port < 1 || port > 65535 || template["type"] != "vmess" ||
		template["network"] != "ws" || template["tls"] != true || validate.Var(host, "hostname_rfc1123") != nil ||
		!strings.HasPrefix(path, "/") || validate.Var(template["uuid"], "uuid") != nil ||
		(template["servername"] != nil && template["servername"] != host) {
		return nil, invalid
	}
	template["name"], template["servername"], template["interface-name"] = "ipguard-probe", host, iface
	return func(ip netip.Addr) (C.Proxy, error) {
		return newProbe(template, ip)
	}, nil
}

func NewVLESSGRPCProbe(raw, iface string) (GRPCProbeFactory, error) {
	template, share, err := parseShare(raw)
	if err != nil {
		return nil, err
	}
	if share.Scheme != "vless" || template["network"] != "grpc" || template["tls"] != true {
		return nil, errors.New("优选测速需要 VLESS + gRPC + TLS 节点")
	}
	delete(template["grpc-opts"].(map[string]any), "grpc-user-agent")
	template["interface-name"] = iface
	return func(ip netip.Addr) (C.Proxy, error) {
		return newProbe(template, ip)
	}, nil
}

func probeIP(ctx context.Context, template map[string]any, ip netip.Addr, target string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if env("PROBE_KERNEL", "mihomo") == "xray" {
		return probeXray(ctx, template, ip, target)
	}
	return probeMihomo(ctx, template, ip, target)
}

func probeMihomo(ctx context.Context, template map[string]any, ip netip.Addr, target string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	proxy, err := newProbe(template, ip)
	if err != nil {
		return 0, errors.New("节点配置加载失败")
	}
	defer proxy.Close()
	// Reachability scans intentionally accept any HTTP response. Preferred
	// quality, unlike connectivity, requires a genuine HTTP 204.
	return withProxyCancellation(ctx, proxy, func() (int, error) {
		delay, err := proxy.URLTest(ctx, target, nil)
		return int(delay), err
	})
}

func MeasureProxyURLTest(ctx context.Context, proxy C.Proxy, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	transport := &http.Transport{
		TLSClientConfig:    &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives:  true,
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			metadata := &C.Metadata{NetWork: C.TCP}
			if err := metadata.SetRemoteAddress(address); err != nil {
				return nil, err
			}
			return proxy.Adapter().DialContext(ctx, metadata)
		},
	}
	defer transport.CloseIdleConnections()
	return withProxyCancellation(ctx, proxy, func() (int, error) {
		started := time.Now()
		// RoundTrip does not follow redirects or consult the environment proxy.
		response, err := transport.RoundTrip(req)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			return 0, fmt.Errorf("优选测速需要 HTTP 204，实际为 HTTP %d", response.StatusCode)
		}
		return max(1, int(time.Since(started).Milliseconds())), nil
	})
}

func withProxyCancellation(ctx context.Context, proxy C.Proxy, measure func() (int, error)) (int, error) {
	// The gRPC transport owns a background context. Closing it on cancellation
	// interrupts its dial/handshake as well as the outer HTTP request.
	closed := make(chan struct{})
	stopClose := context.AfterFunc(ctx, func() {
		_ = proxy.Close()
		close(closed)
	})
	delay, err := measure()
	if !stopClose() {
		<-closed
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	return delay, nil
}
