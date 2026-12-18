package ipguard

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingBoxCandidateConfiguration(t *testing.T) {
	ip := netip.MustParseAddr("203.0.113.40")
	vless := "vless://f84c3a36-7789-45df-9c53-61cbde27cbca@origin.example.org:443?security=tls&sni=edge.example.org&type="
	for _, tc := range []struct{ raw, transport, field, want string }{
		{vless + "grpc&serviceName=test", "grpc", "service_name", "test"},
		{vless + "httpupgrade&host=transport.example.org&path=%2Ftunnel", "httpupgrade", "host", "transport.example.org"},
		{vmessFixture("hk.example.org"), "ws", "", ""},
	} {
		t.Run(tc.transport, func(t *testing.T) {
			var template map[string]any
			var err error
			if tc.transport == "ws" {
				template, err = preferredProbeTemplate(tc.raw, "")
			} else {
				template, _, err = parseShare(tc.raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := singBoxOutbound(template, ip, "")
			if err != nil {
				t.Fatal(err)
			}
			stream := out["transport"].(map[string]any)
			tlsOptions := out["tls"].(map[string]any)
			if out["server"] != ip.String() || stream["type"] != tc.transport ||
				(tc.field != "" && stream[tc.field] != tc.want) ||
				tlsOptions["server_name"] != template["servername"] || tlsOptions["insecure"] != nil {
				t.Fatal("candidate substitution changed TLS or transport identity")
			}
			if bin := os.Getenv("SING_BOX_TEST_BIN"); bin != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bin, "check", "-c", "stdin")
				data, _ := json.Marshal(map[string]any{"outbounds": []any{out}})
				cmd.Stdin = bytes.NewReader(data)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("official sing-box rejected generated config: %v: %s", err, output)
				}
			}
		})
	}
}

func TestRealProxyLatencyGETAndNoRedirect(t *testing.T) {
	var count atomic.Int32
	var wrongMethod atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			wrongMethod.Store(true)
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/204", http.StatusFound)
			return
		}
		count.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	transport := s.Client().Transport
	if ms, err := realProxyLatency(ctx, transport, s.URL+"/204"); err != nil || ms < 1 || count.Load() != 2 {
		t.Fatalf("two valid 204 samples expected: %d %d %v", ms, count.Load(), err)
	}
	if _, err := realProxyLatency(ctx, transport, s.URL+"/redirect"); err == nil || count.Load() != 2 {
		t.Fatal("a redirect must not become a successful 204")
	}
	if wrongMethod.Load() {
		t.Fatal("expected GET")
	}
}

func TestSingBoxLoopbackLatencyAndDownload(t *testing.T) {
	bin := os.Getenv("SING_BOX_TEST_BIN")
	if bin == "" {
		t.Skip("provide SING_BOX_TEST_BIN for the local real-process test")
	}
	t.Setenv("SING_BOX_BIN", bin)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/204" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write(bytes.Repeat([]byte("data"), 1<<19))
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Only this test uses direct as an outbound, to keep all traffic local.
	transport, stop, err := startSingBox(ctx, map[string]any{"type": "direct"})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if ms, err := realProxyLatency(ctx, transport, s.URL+"/204"); err != nil || ms <= 0 {
		t.Fatalf("loopback 204: %d %v", ms, err)
	}
	if sample, err := downloadThroughput(ctx, transport, s.URL+"/data", 1<<20); err != nil || sample.bytesRead != 1<<20 || sample.SpeedMiBs <= 0 {
		t.Fatalf("loopback download: %#v %v", sample, err)
	}
}

func requireSingBox(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("SING_BOX_TEST_BIN")
	if bin == "" {
		t.Skip("provide SING_BOX_TEST_BIN for local real-process tests")
	}
	return bin
}

func startSyntheticNode(t *testing.T, ctx context.Context, bin string, inbound map[string]any) (int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	inbound["listen"], inbound["listen_port"] = "127.0.0.1", port
	config, err := json.Marshal(map[string]any{"inbounds": []any{inbound},
		"outbounds": []any{map[string]string{"type": "direct"}}})
	if err != nil {
		t.Fatal(err)
	}
	server := exec.CommandContext(ctx, bin, "run", "-c", "stdin")
	server.Stdin = bytes.NewReader(config)
	var output bytes.Buffer
	server.Stderr = &output
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { _ = server.Process.Kill(); _ = server.Wait() })
	t.Cleanup(stop)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond)
		if err == nil {
			c.Close()
			return port, stop
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	t.Fatalf("local sing-box fixture failed: %s", output.String())
	return 0, nil
}

func TestSingBoxSyntheticProtocols(t *testing.T) {
	bin := requireSingBox(t)
	t.Setenv("SING_BOX_BIN", bin)
	cert, key := syntheticTLS(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/204":
			w.WriteHeader(http.StatusNoContent)
		case "/503":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write(bytes.Repeat([]byte("file"), 1<<18))
		}
	}))
	defer origin.Close()

	for _, pair := range []struct{ protocol, transport string }{
		{"vless", "grpc"}, {"vmess", "ws"}, {"vless", "httpupgrade"}, {"trojan", "ws"}, {"vless", "tcp"},
	} {
		t.Run(pair.protocol+"/"+pair.transport, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			ip := netip.MustParseAddr("127.0.0.1")
			const passwd = "synthetic-test-password"
			in := map[string]any{"type": pair.protocol, "users": []any{map[string]string{"uuid": testUUID}},
				"tls": map[string]any{"enabled": true, "certificate": cert, "key": key}}
			if pair.protocol == "trojan" {
				in["users"] = []any{map[string]string{"password": passwd}}
			}
			stream := map[string]any{"type": pair.transport}
			switch pair.transport {
			case "grpc":
				stream["service_name"] = "sample"
			case "ws", "httpupgrade":
				stream["path"] = "/sample"
			}
			if pair.transport != "tcp" {
				in["transport"] = stream
			}
			port, stopNode := startSyntheticNode(t, ctx, bin, in)
			defer stopNode()
			var template map[string]any
			var err error
			if pair.protocol == "vmess" {
				raw := fmt.Sprintf("vmess://%s@not-resolvable.invalid:%d?security=tls&type=ws&host=probe.example&sni=probe.example&path=%%2Fsample", testUUID, port)
				template, err = preferredProbeTemplate(raw, "")
			} else {
				credential := testUUID
				if pair.protocol == "trojan" {
					credential = passwd
				}
				raw := fmt.Sprintf("%s://%s@not-resolvable.invalid:%d?security=tls&type=%s&sni=probe.example&host=probe.example&path=%%2Fsample&serviceName=sample", pair.protocol, credential, port, pair.transport)
				template, _, err = parseShare(raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := singBoxOutbound(template, ip, "")
			if err != nil {
				t.Fatal(err)
			}
			out["tls"].(map[string]any)["certificate"] = cert // trust only the synthetic certificate
			proxy, stop, err := startSingBox(ctx, out)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			if ms, err := MeasureProxyURLTest(ctx, proxy, origin.URL+"/204"); err != nil || ms <= 0 {
				t.Fatalf("protocol connectivity: %d %v", ms, err)
			}
			if _, err := MeasureProxyURLTest(ctx, proxy, origin.URL+"/503"); err == nil {
				t.Fatal("qualifying delay accepted non-204")
			}
			if sample, err := downloadThroughput(ctx, proxy, origin.URL+"/data", 1<<20); err != nil || sample.bytesRead != 1<<20 {
				t.Fatalf("protocol download: %#v %v", sample, err)
			}
			out["tls"].(map[string]any)["server_name"] = "wrong.example"
			bad, badStop, err := startSingBox(ctx, out)
			if err != nil {
				t.Fatal(err)
			}
			defer badStop()
			if _, err := MeasureProxyURLTest(ctx, bad, origin.URL+"/204"); err == nil {
				t.Fatal("incorrect TLS server name accepted")
			}
		})
	}
}

func syntheticTLS(t *testing.T) (string, string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "probe.example"},
		DNSNames: []string{"probe.example"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
}
