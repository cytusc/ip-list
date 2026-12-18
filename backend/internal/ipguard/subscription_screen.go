package ipguard

import (
	"context"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"
)

// SubscriptionScreenResult is intentionally local-only. It does not contain
// names, addresses, profile URLs, or credentials.
type SubscriptionScreenResult struct {
	Protocol    string `json:"protocol"`
	FailureKind string `json:"failure_kind,omitempty"`
	ProxyLatency
}

// NewXraySubscriptionScreen creates a local, bounded diagnostic for the
// subscription's original endpoints. It never writes to the cloud archive.
func NewXraySubscriptionScreen(iface string) (func(context.Context, string, string) SubscriptionScreenResult, error) {
	source, err := diagnosticIPv4(iface)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, raw, target string) SubscriptionScreenResult {
		protocol, out, failure := subscriptionXrayOutbound(raw)
		result := SubscriptionScreenResult{Protocol: protocol, FailureKind: failure}
		if failure != "" {
			return result
		}
		if source != "" {
			out["sendThrough"] = source
		}
		tr, stop, err := startXrayDiagnostic(ctx, out)
		if err != nil {
			result.FailureKind = "core_start_failed"
			if ctx.Err() != nil {
				result.FailureKind = ProbeFailureKind(ctx.Err())
			}
			return result
		}
		defer stop()
		result.ProxyLatency, err = MeasureProxyLatencyDetails(ctx, tr, target)
		result.FailureKind = ProbeFailureKind(err)
		return result
	}, nil
}

// Return only an allowlisted protocol/failure label, never parser or core
// errors that might contain a profile secret.
func subscriptionXrayOutbound(raw string) (string, map[string]any, string) {
	scheme, _, _ := strings.Cut(raw, "://")
	proto := map[string]string{"vless": "vless-grpc", "vmess": "vmess-ws", "hysteria2": "hysteria2", "hy2": "hysteria2", "ss": "ss2022"}[scheme]
	if proto == "" {
		return "unknown", nil, "unsupported_protocol"
	}
	bad := func() (string, map[string]any, string) { return proto, nil, "invalid_node_config" }
	if len(raw) > 8192 || strings.ContainsAny(raw, " \t\r\n") || !strings.HasPrefix(raw, scheme+"://") {
		return bad()
	}
	if proto == "vmess-ws" || proto == "vless-grpc" {
		var template map[string]any
		var err error
		if proto == "vmess-ws" {
			template, err = vmessWSTemplate(raw)
		} else {
			template, err = vlessGRPCProbeTemplateForCore(raw, "", true)
		}
		if err != nil {
			return bad()
		}
		stream, err := xrayProbeStream(template)
		if err != nil {
			return bad()
		}
		if proto == "vmess-ws" {
			ws := template["ws-opts"].(map[string]any)
			if n, _ := ws["max-early-data"].(int); n > 0 {
				return bad()
			}
		}
		protocol := scheme
		user := map[string]any{"id": template["uuid"], "encryption": "none"}
		if scheme == "vmess" {
			user = map[string]any{"id": template["uuid"], "alterId": template["alterId"], "security": template["cipher"]}
		}
		return proto, map[string]any{"protocol": protocol, "streamSettings": stream,
			"settings": map[string]any{"vnext": []any{map[string]any{
				"address": template["server"], "port": template["port"], "users": []any{user},
			}}}}, ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.User.Username() == "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return bad()
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return bad()
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return bad()
	}
	if proto == "hysteria2" {
		for k, v := range q {
			if len(v) != 1 || (k != "sni" && !(k == "insecure" && (v[0] == "0" || v[0] == "false"))) {
				return bad()
			}
		}
		auth := u.User.Username()
		if password, set := u.User.Password(); set {
			auth += ":" + password
		}
		sni := q.Get("sni")
		if sni == "" {
			sni = u.Hostname()
		}
		return proto, map[string]any{"protocol": "hysteria",
			"settings": map[string]any{"version": 2, "address": u.Hostname(), "port": port},
			"streamSettings": map[string]any{"network": "hysteria", "security": "tls",
				"tlsSettings":      map[string]any{"serverName": sni, "alpn": []string{"h3"}},
				"hysteriaSettings": map[string]any{"version": 2, "auth": auth},
			}}, ""
	}
	for k, v := range q {
		if k != "udp" || len(v) != 1 || (v[0] != "true" && v[0] != "false" && v[0] != "1" && v[0] != "0") {
			return bad()
		}
	}
	method, password := u.User.Username(), ""
	var set bool
	if password, set = u.User.Password(); !set {
		encoded := method
		for _, encoding := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
			if b, err := encoding.DecodeString(encoded); err == nil {
				method, password, set = strings.Cut(string(b), ":")
				break
			}
		}
	}
	keyBytes := map[string]int{"2022-blake3-aes-128-gcm": 16, "2022-blake3-aes-256-gcm": 32}[method]
	if !set || keyBytes == 0 || password == "" {
		return bad()
	}
	for _, key := range strings.Split(password, ":") {
		decoded, err := base64.StdEncoding.DecodeString(key)
		if err != nil || len(decoded) != keyBytes {
			return bad()
		}
	}
	return proto, map[string]any{"protocol": "shadowsocks", "settings": map[string]any{
		"servers": []any{map[string]any{"address": u.Hostname(), "port": port, "method": method, "password": password}},
	}}, ""
}
