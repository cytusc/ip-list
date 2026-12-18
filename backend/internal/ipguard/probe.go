package ipguard

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Validate the supported URI fields once; candidate substitution changes only
// the dial address, never the original TLS name or HTTP authority.
var ErrGRPCMultiRequiresXray = errors.New("gRPC multi mode requires explicit Xray diagnostics")

func parseShare(raw string) (map[string]any, *url.URL, error) {
	return parseShareForCore(raw, false)
}

func parseShareForCore(raw string, explicitXray bool) (map[string]any, *url.URL, error) {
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
	// v2rayN exports an empty authority for gRPC. It means no override.
	if u.Scheme == "vless" && q.Get("type") == "grpc" && len(q["authority"]) == 1 && q.Get("authority") == "" {
		q.Del("authority")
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
	if q.Get("type") == "grpc" {
		switch q.Get("mode") {
		case "", "gun":
		case "multi":
			if !explicitXray || u.Scheme != "vless" || q.Get("security") != "tls" {
				return nil, nil, ErrGRPCMultiRequiresXray
			}
		default:
			return nil, nil, errors.New("unsupported gRPC mode")
		}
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
	return proxyTemplateFromURI(u, q, port), &normalized, nil
}

func proxyTemplateFromURI(u *url.URL, q url.Values, port int) map[string]any {
	network := q.Get("type")
	if network == "" {
		network = "tcp"
	}
	tlsEnabled := q.Get("security") == "tls"
	template := map[string]any{"type": u.Scheme, "server": u.Hostname(), "port": port,
		"network": network, "tls": tlsEnabled, "servername": q.Get("sni")}
	if u.Scheme == "trojan" {
		template["password"] = u.User.Username()
	} else {
		template["uuid"] = u.User.Username()
		switch q.Get("packetEncoding") {
		case "none":
			template["packet-encoding"] = ""
		case "packet":
			template["packet-encoding"] = "packetaddr"
		default:
			template["packet-encoding"] = "xudp"
		}
	}
	addTLSOptions(template, q.Get("alpn"), q.Get("fp"), tlsEnabled && u.Scheme != "trojan")
	switch network {
	case "grpc":
		opts := map[string]any{"grpc-service-name": q.Get("serviceName")}
		if q.Get("mode") == "multi" {
			opts["multi-mode"] = true
		}
		template["grpc-opts"] = opts
	case "ws", "httpupgrade":
		path := q.Get("path")
		if path == "" {
			path = "/"
		}
		template["network"] = "ws"
		template["ws-opts"] = map[string]any{"path": path, "headers": map[string]any{"Host": q.Get("host")},
			"v2ray-http-upgrade": network == "httpupgrade"}
	case "xhttp":
		opts := map[string]any{}
		for _, key := range []string{"path", "host", "mode"} {
			if value := q.Get(key); value != "" {
				opts[key] = value
			}
		}
		template["xhttp-opts"] = opts
	}
	return template
}

func addTLSOptions(template map[string]any, alpn, fp string, defaultChrome bool) {
	if alpn != "" {
		template["alpn"] = strings.Split(alpn, ",")
	}
	if fp == "" && defaultChrome {
		fp = "chrome"
	}
	if fp != "" {
		template["client-fingerprint"] = fp
	}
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

// Reuse the parsed template, but never share a process between candidate IPs.
type URLTestProbeFactory func(context.Context, netip.Addr) (http.RoundTripper, func(), error)

func NewURLTestProbe(raw, iface string) (URLTestProbeFactory, error) {
	template, err := preferredProbeTemplate(raw, iface)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, ip netip.Addr) (http.RoundTripper, func(), error) {
		return singBoxProbeTransport(ctx, template, ip, iface)
	}, nil
}

func preferredProbeTemplate(raw, iface string) (map[string]any, error) {
	if !strings.HasPrefix(raw, "vmess://") {
		return vlessGRPCProbeTemplate(raw, iface)
	}
	invalid := errors.New("优选测速需要有效的 VMess WS TLS 节点")
	if len(raw) > 8192 || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, invalid
	}
	template, err := vmessWSTemplate(raw)
	if err != nil {
		return nil, invalid
	}
	template["interface-name"] = iface
	return template, nil
}

// Preferred VMess historically accepts only WS+TLS, in either v2rayN
// base64-JSON or Xray AEAD URL form. That restriction is unchanged.
func vmessWSTemplate(raw string) (map[string]any, error) {
	invalid := errors.New("invalid VMess WS/TLS share link")
	var server, host, sni, uuid, path, cipher, alpn, fp, network, security string
	var port, alterID int
	var earlyDataHeader string
	var err error
	encoded := strings.TrimPrefix(raw, "vmess://")
	var decoded []byte
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, e := encoding.DecodeString(encoded); e == nil {
			decoded = b
			break
		}
	}
	if decoded != nil {
		var fields map[string]any
		if json.Unmarshal(decoded, &fields) != nil {
			return nil, invalid
		}
		get := func(k string) string { s, _ := fields[k].(string); return s }
		server, host, sni, uuid, path = get("add"), get("host"), get("sni"), get("id"), get("path")
		cipher, alpn, fp, network, security = get("scy"), get("alpn"), get("fp"), strings.ToLower(get("net")), strings.ToLower(get("tls"))
		if get("type") == "http" {
			return nil, invalid
		}
		port, err = strconv.Atoi(fmt.Sprint(fields["port"]))
		if err != nil {
			return nil, invalid
		}
		if fields["aid"] != nil {
			alterID, err = strconv.Atoi(fmt.Sprint(fields["aid"]))
			if err != nil {
				return nil, invalid
			}
		}
		if path == "" {
			path = "/"
		}
	} else {
		u, err := url.Parse(raw)
		if err != nil || u.User == nil || u.Path != "" {
			return nil, invalid
		}
		if _, hasPassword := u.User.Password(); hasPassword {
			return nil, invalid
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return nil, invalid
		}
		port, err = strconv.Atoi(u.Port())
		if err != nil {
			return nil, invalid
		}
		server, host, sni, uuid, path = u.Hostname(), q.Get("host"), q.Get("sni"), u.User.Username(), q.Get("path")
		cipher, alpn, fp, network, security = q.Get("encryption"), q.Get("alpn"), q.Get("fp"), q.Get("type"), q.Get("security")
		earlyDataHeader = q.Get("eh")
		if fp == "" {
			fp = "chrome"
		}
	}
	if server == "" || port < 1 || port > 65535 || alterID < 0 ||
		network != "ws" || !strings.HasSuffix(security, "tls") ||
		validate.Var(host, "hostname_rfc1123") != nil || validate.Var(uuid, "uuid") != nil ||
		(sni != "" && sni != host) || !strings.HasPrefix(path, "/") {
		return nil, invalid
	}
	if cipher == "" {
		cipher = "auto"
	}
	ws := map[string]any{"path": path, "headers": map[string]any{"Host": host}}
	pathURL, err := url.Parse(path)
	if err != nil {
		return nil, invalid
	}
	pathQuery := pathURL.Query()
	earlyData := pathQuery.Get("ed")
	if decoded == nil {
		u, _ := url.Parse(raw)
		earlyData = u.Query().Get("ed")
	} else if header := pathQuery.Get("eh"); header != "" {
		earlyDataHeader = header
	}
	if earlyData != "" {
		n, err := strconv.Atoi(earlyData)
		if err != nil || n < 0 {
			return nil, invalid
		}
		if earlyDataHeader == "" {
			earlyDataHeader = "Sec-WebSocket-Protocol"
		}
		if decoded != nil {
			pathQuery.Del("ed")
			pathURL.RawQuery = pathQuery.Encode()
			ws["path"] = pathURL.String()
		}
		ws["max-early-data"] = n
		ws["early-data-header-name"] = earlyDataHeader
	}
	template := map[string]any{"type": "vmess", "tls": true, "uuid": uuid, "server": server,
		"servername": host, "port": port, "network": "ws", "cipher": cipher, "alterId": alterID,
		"ws-opts": ws, "packet-encoding": "xudp"}
	addTLSOptions(template, alpn, fp, false)
	return template, nil
}

func vlessGRPCProbeTemplate(raw, iface string) (map[string]any, error) {
	return vlessGRPCProbeTemplateForCore(raw, iface, false)
}

func vlessGRPCProbeTemplateForCore(raw, iface string, explicitXray bool) (map[string]any, error) {
	template, share, err := parseShareForCore(raw, explicitXray)
	if err != nil {
		return nil, err
	}
	if share.Scheme != "vless" || template["network"] != "grpc" || template["tls"] != true {
		return nil, errors.New("优选测速需要 VLESS + gRPC + TLS 节点")
	}
	template["interface-name"] = iface
	return template, nil
}

func proxyKernelBinary(template map[string]any) string {
	if template["network"] == "xhttp" || env("PROBE_KERNEL", "sing-box") == "xray" {
		return env("XRAY_BIN", "/usr/local/bin/xray")
	}
	return singBoxBinary()
}

func probeIP(ctx context.Context, template map[string]any, ip netip.Addr, target string) (int, error) {
	return measureProxyConnectivity(ctx, template, ip, target, target == cloudProbeTarget)
}

func measureProxyConnectivity(ctx context.Context, template map[string]any, ip netip.Addr, target string, require204 bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if template["network"] == "xhttp" || env("PROBE_KERNEL", "sing-box") == "xray" {
		return probeXray(ctx, template, ip, target)
	}
	transport, closeProbe, err := singBoxProbeTransport(ctx, template, ip, "")
	if err != nil {
		return 0, err
	}
	defer closeProbe()
	if require204 {
		return realProxyLatency(ctx, transport, target)
	}
	// Manual scans historically considered every origin HTTP status reachable.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	started := time.Now()
	res, err := transport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return max(1, int(time.Since(started).Milliseconds())), nil
}
