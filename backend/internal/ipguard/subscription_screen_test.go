package ipguard

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestSubscriptionXrayOutboundProtocols(t *testing.T) {
	const id = "49f2f964-46d4-4ba6-a5f7-3fd4234a89a1"
	vmess := "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"add":"edge.example","host":"site.example","sni":"site.example","id":"`+id+`","port":"443","aid":"0","net":"ws","tls":"tls","scy":"auto","path":"/ws"}`))
	password := base64.StdEncoding.EncodeToString(make([]byte, 32))
	info := "2022-blake3-aes-256-gcm:" + password
	ss := "ss://" + base64.RawURLEncoding.EncodeToString([]byte(info)) + "@edge.example:443?udp=true"
	explicitSS := "ss://" + url.UserPassword("2022-blake3-aes-256-gcm", password).String() + "@edge.example:443"
	for _, c := range []struct{ url, proto, outbound, preserves string }{
		{vmess, "vmess-ws", "vmess", "/ws"},
		{"vless://" + id + "@edge.example:443?security=tls&type=grpc&sni=site.example&serviceName=probe&mode=multi", "vless-grpc", "vless", `"multiMode":true`},
		{"hysteria2://a%3Ab@edge.example:443?sni=site.example", "hysteria2", "hysteria", `"auth":"a:b"`},
		{ss, "ss2022", "shadowsocks", "2022-blake3-aes-256-gcm"},
		{explicitSS, "ss2022", "shadowsocks", "2022-blake3-aes-256-gcm"},
	} {
		p, o, f := subscriptionXrayOutbound(c.url)
		b, _ := json.Marshal(o)
		if f != "" || p != c.proto || o["protocol"] != c.outbound || !strings.Contains(string(b), c.preserves) || !strings.Contains(string(b), "edge.example") {
			t.Errorf("%s: profile did not produce the required Xray config", c.proto)
		}
	}
}

func TestSubscriptionXrayRejectsUnsupportedSettings(t *testing.T) {
	for _, raw := range []string{
		"hysteria2://secret@edge.example:443?insecure=1",
		"hysteria2://secret@edge.example:443?sni=one.example&sni=two.example",
		"hysteria2://secret@edge.example:443?obfs=salamander",
		"ss://2022-blake3-aes-256-gcm:invalid@edge.example:443",
		"hysteria2://secret@edge.example:notaport",
		"unsupported://secret@example.test",
	} {
		_, o, f := subscriptionXrayOutbound(raw)
		if o != nil || (f != "invalid_node_config" && f != "unsupported_protocol") {
			t.Fatal("unsupported profile or options were accepted")
		}
	}
}
