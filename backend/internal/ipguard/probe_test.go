package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testUUID = "11111111-1111-4111-8111-111111111111"

func TestGRPCProbeTimeout(t *testing.T) {
	t.Setenv("SING_BOX_BIN", requireSingBox(t))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			<-done // Accept TCP but never complete the gRPC handshake.
		}
	}()
	addr := listener.Addr().(*net.TCPAddr).AddrPort()
	template, _, err := parseShare(fmt.Sprintf("vless://%s@localhost:%d?security=none&type=grpc", testUUID, addr.Port()))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err = probeIP(ctx, template, addr.Addr(), "http://probe.example/"); err == nil {
		t.Fatal("stalled gRPC handshake succeeded")
	}
	if ctx.Err() == nil || time.Since(started) > 2*time.Second {
		t.Fatalf("gRPC probe did not respect its timeout: %v (%s)", err, time.Since(started))
	}
}

func TestShareLinkParameters(t *testing.T) {
	for _, transport := range []string{"httpupgrade", "xhttp", "grpc"} {
		t.Run(transport, func(t *testing.T) {
			raw := "vless://" + testUUID + "@original.example:443?encryption=none&security=tls&sni=sni.example&type=" + transport + "&path=%2Fhu&host=host.example&mode=packet-up&alpn=h2&serviceName=svc#Test"
			if transport == "grpc" {
				raw = strings.Replace(raw, "host=host.example", "host=sni.example&packetEncoding=xudp&fp=chrome", 1)
				raw = strings.Replace(raw, "mode=packet-up", "mode=gun", 1)
			}
			config, _, err := parseShare(raw)
			if err != nil {
				t.Fatal(err)
			}
			config["server"] = "192.0.2.1"
			encoded, _ := json.Marshal(config)
			s := string(encoded)
			if config["servername"] != "sni.example" || !strings.Contains(s, "h2") {
				t.Fatalf("SNI/ALPN lost: %s", s)
			}
			switch transport {
			case "httpupgrade":
				if !strings.Contains(s, "host.example") || !strings.Contains(s, "/hu") {
					t.Fatal(s)
				}
			case "xhttp":
				if !strings.Contains(s, "packet-up") || !strings.Contains(s, "host.example") || !strings.Contains(s, "/hu") {
					t.Fatal(s)
				}
			case "grpc":
				if !strings.Contains(s, "svc") || config["packet-encoding"] != "xudp" || config["client-fingerprint"] != "chrome" {
					t.Fatal(s)
				}
			}
		})
	}
	config, _, err := parseShare("vless://" + testUUID + "@original.example:443?security=tls&type=ws")
	if err != nil || config["servername"] != "original.example" {
		t.Fatal("implicit SNI not preserved", err)
	}
	for _, suffix := range []string{"&unknown=true", "&security=none", "&encryption=unsupported", "&type=kcp"} {
		_, _, err := parseShare("vless://" + testUUID + "@original.example:443?security=tls" + suffix)
		if err == nil {
			t.Fatalf("accepted invalid parameters %s", suffix)
		}
	}
}
func TestExpandPrefixes(t *testing.T) {
	ips, err := expandPrefixes([]string{"192.0.2.0/30", "192.0.2.1/32"})
	if err != nil || len(ips) != 4 {
		t.Fatalf("unexpected %v %v", ips, err)
	}
	for _, cidr := range []string{"0.0.0.0/0", "2001:db8::/32", "2001:db8::/127", "::1/128", "::ffff:192.0.2.1/128", "192.0.2.1/24"} {
		if _, err := expandPrefixes([]string{cidr}); err == nil {
			t.Fatal("accepted", cidr)
		}
	}
	ips, err = expandPrefixes([]string{"255.255.255.255/32"})
	if err != nil || len(ips) != 1 {
		t.Fatal("address boundary failed", err)
	}
}

// Compare per-IP URI parsing with reusing the validated task template.
func BenchmarkProbeSetup(b *testing.B) {
	raw := "vless://" + testUUID + "@original.example:443?security=tls&type=grpc&serviceName=svc"
	template, _, err := parseShare(raw)
	if err != nil {
		b.Fatal(err)
	}
	ip := netip.MustParseAddr("192.0.2.1")
	for _, reuse := range []bool{false, true} {
		b.Run(fmt.Sprintf("reuse=%t", reuse), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				config := template
				if !reuse {
					var err error
					config, _, err = parseShare(raw)
					if err != nil {
						b.Fatal(err)
					}
				}
				if _, err := singBoxOutbound(config, ip, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestProbeInterface(t *testing.T) {
	t.Setenv("PROBE_INTERFACE", "test-egress")
	template, _, err := parseShare("vless://" + testUUID + "@original.example:443?security=tls&type=httpupgrade&host=front.example&sni=front.example")
	if err != nil {
		t.Fatal(err)
	}
	out, err := singBoxOutbound(template, netip.MustParseAddr("192.0.2.7"), "")
	if err != nil {
		t.Fatal(err)
	}
	if out["bind_interface"] != "test-egress" || out["server"] != "192.0.2.7" || template["server"] != "original.example" ||
		out["tls"].(map[string]any)["server_name"] != "front.example" ||
		out["transport"].(map[string]any)["host"] != "front.example" {
		t.Fatal("probe ignored egress or modified original identity")
	}
}

func TestXHTTPUsesXray(t *testing.T) {
	t.Setenv("PROBE_KERNEL", "sing-box")
	t.Setenv("XRAY_BIN", "xray-test")
	raw := "vless://" + testUUID + "@original.example:443?security=tls&type=xhttp&host=edge.example&sni=edge.example&path=%2Fx&mode=packet-up"
	template, _, err := parseShare(raw)
	if err != nil {
		t.Fatal(err)
	}
	settings := template["xhttp-opts"].(map[string]any)
	if proxyKernelBinary(template) != "xray-test" || settings["host"] != "edge.example" || settings["path"] != "/x" || settings["mode"] != "packet-up" {
		t.Fatalf("XHTTP transport or authority lost: %+v", settings)
	}
}

func TestTrojanShareCompatibility(t *testing.T) {
	for _, kernel := range []string{"sing-box", "xray"} {
		t.Run(kernel, func(t *testing.T) {
			t.Setenv("PROBE_KERNEL", kernel)
			raw := "trojan://test-password@original.example:443?security=tls&sni=sni.example&type=ws&path=%2Ftrojan-ws&host=host.example#Trojan"
			template, _, err := parseShare(raw)
			if err != nil {
				t.Fatal(err)
			}
			if template["type"] != "trojan" || template["password"] != "test-password" || template["servername"] != "sni.example" {
				t.Fatal("Trojan credentials or SNI lost")
			}
			encoded, _ := json.Marshal(template["ws-opts"])
			if !strings.Contains(string(encoded), "/trojan-ws") || !strings.Contains(string(encoded), "host.example") {
				t.Fatal("WS path or Host lost")
			}
			ip := netip.MustParseAddr("192.0.2.1")
			out := xrayOutbound(template, ip, 443, map[string]any{"network": "ws"})
			encoded, _ = json.Marshal(out)
			if out["protocol"] != "trojan" || !strings.Contains(string(encoded), `"password":"test-password"`) || strings.Contains(string(encoded), "vnext") {
				t.Fatal("wrong Xray Trojan outbound")
			}
			link, err := nodeLink(raw, "Trojan", ip)
			if err != nil || nodePoolProtocol(link) != "trojan/ws" || !strings.Contains(link, "sni=sni.example") || !strings.Contains(link, "192.0.2.1:443") {
				t.Fatal("Trojan pool or generated link invalid", err)
			}
		})
	}
	for _, raw := range []string{"trojan://@original.example:443?type=ws", "trojan://pass@original.example:443?security=none&type=ws"} {
		if _, _, err := parseShare(raw); err == nil {
			t.Fatal("accepted invalid Trojan")
		}
	}
}

func TestXHTTPProbeThroughLocalXray(t *testing.T) {
	bin := os.Getenv("XRAY_TEST_BIN")
	if bin == "" {
		t.Skip("provide XRAY_TEST_BIN for the local XHTTP fallback test")
	}
	t.Setenv("XRAY_BIN", bin)
	t.Setenv("PROBE_KERNEL", "sing-box")
	t.Setenv("PROBE_INTERFACE", "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	cfg := map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"inbounds": []any{map[string]any{"listen": "127.0.0.1", "port": port, "protocol": "vless",
			"settings": map[string]any{"clients": []any{map[string]string{"id": testUUID}}, "decryption": "none"},
			"streamSettings": map[string]any{"network": "xhttp", "xhttpSettings": map[string]string{
				"path": "/fixture", "host": "edge.example", "mode": "packet-up"}}}},
		// Only the synthetic origin is allowed through the temporary fixture.
		"outbounds": []any{map[string]any{"protocol": "freedom", "settings": map[string]any{
			"finalRules": []any{map[string]any{"action": "allow", "network": "tcp",
				"ip": []string{"127.0.0.1/32"}, "port": origin.Listener.Addr().(*net.TCPAddr).Port}},
		}}},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run", "-config", "stdin:")
	cmd.Stdin = bytes.NewReader(data)
	var output bytes.Buffer
	cmd.Stderr, cmd.Stdout = &output, &output
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for {
		conn, dialErr := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			break
		}
		select {
		case <-ctx.Done():
			_ = cmd.Wait()
			t.Fatalf("local Xray fixture was not ready: %s", output.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	raw := fmt.Sprintf("vless://%s@not-resolvable.invalid:%d?security=none&type=xhttp&host=edge.example&path=%%2Ffixture&mode=packet-up", testUUID, port)
	template, _, err := parseShare(raw)
	if err != nil {
		t.Fatal(err)
	}
	if delay, err := probeIP(ctx, template, netip.MustParseAddr("127.0.0.1"), origin.URL); err != nil || delay <= 0 {
		t.Fatalf("local XHTTP fallback: %d %v", delay, err)
	}
}
