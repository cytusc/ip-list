package ipguard

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyLatencyDetailsDistinguishesReuseAndTargetStatus(t *testing.T) {
	var closeAfter atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/denied" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if closeAfter.Load() {
			w.Header().Set("Connection", "close")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	httpTransport := &http.Transport{}
	defer httpTransport.CloseIdleConnections()
	details, err := MeasureProxyLatencyDetails(ctx, httpTransport, server.URL)
	if err != nil || details.FirstMS <= 0 || details.ReusedMS <= 0 || details.BestMS != min(details.FirstMS, details.ReusedMS) {
		t.Fatalf("first/reused latency: %#v %v", details, err)
	}
	closeAfter.Store(true)
	httpTransport.CloseIdleConnections()
	details, err = MeasureProxyLatencyDetails(ctx, httpTransport, server.URL)
	if err != nil || details.FirstMS <= 0 || details.ReusedMS != 0 {
		t.Fatalf("reconnecting request is not reuse: %#v %v", details, err)
	}
	_, err = MeasureProxyLatencyDetails(ctx, httpTransport, server.URL+"/denied")
	if ProbeFailureKind(err) != "target_http_status" {
		t.Fatalf("ordinary HTTP 403 must not look like a gRPC transport failure: %v", err)
	}
}

func TestSingBoxTransportDoesNotCarryOld403IntoNextRequest(t *testing.T) {
	reject := &grpcRejections{next: make(chan struct{})}
	var call int
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		call++
		if call == 1 || call == 3 {
			reject.record()
			return nil, io.EOF
		}
		return nil, context.DeadlineExceeded
	}}
	probe := &singBoxProbeHTTP{Transport: transport, forbidden: reject}
	for i, want := range []error{errGRPCTransportForbidden, context.DeadlineExceeded, errGRPCTransportForbidden} {
		req, err := http.NewRequest(http.MethodGet, "http://example.invalid/generate_204", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := probe.RoundTrip(req); !errors.Is(err, want) {
			t.Fatalf("request %d got %v, want %v", i+1, err, want)
		}
	}
}

func grpcFixtureCertificate(t *testing.T, server *httptest.Server) (cert, key, domain string) {
	t.Helper()
	c := server.TLS.Certificates[0]
	privateKey, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey})),
		"example.com"
}

func TestSingBoxRealGRPCForbiddenIsNotTargetStatus(t *testing.T) {
	t.Setenv("SING_BOX_BIN", requireSingBox(t))
	var hit atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && r.URL.Path == "/diag/Tun" {
			hit.Add(1)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	cert, _, domain := grpcFixtureCertificate(t, server)
	_, port, _ := strings.Cut(server.Listener.Addr().String(), ":")
	p, _ := strconv.Atoi(port)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	proxy, stop, err := startSingBox(ctx, map[string]any{
		"type": "vless", "server": "127.0.0.1", "server_port": p,
		"uuid":      "49f2f964-46d4-4ba6-a5f7-3fd4234a89a1",
		"transport": map[string]any{"type": "grpc", "service_name": "diag"},
		"tls":       map[string]any{"enabled": true, "server_name": domain, "certificate": []string{cert}, "alpn": []string{"h2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	measured, err := MeasureProxyLatencyDetails(ctx, proxy, "http://127.0.0.1:1/generate_204")
	if !errors.Is(err, errGRPCTransportForbidden) || ProbeFailureKind(err) != "grpc_transport_forbidden" || measured.BestMS != 0 || hit.Load() < 1 {
		t.Fatalf("want outer gRPC 403, got %#v %v (gRPC calls=%d)", measured, err, hit.Load())
	}
}

func TestXrayExplicitGRPCDiagnosticViaRealTLSNode(t *testing.T) {
	xray := os.Getenv("XRAY_TEST_BIN")
	if xray == "" {
		t.Skip("provide XRAY_TEST_BIN for real Xray diagnostic test")
	}
	t.Setenv("XRAY_BIN", xray)
	certificateServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	cert, key, domain := grpcFixtureCertificate(t, certificateServer)
	certificateServer.Close()

	const id = "49f2f964-46d4-4ba6-a5f7-3fd4234a89a1"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "diagnostic.invalid:80" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		for i := 0; i < 2; i++ {
			r, err := http.ReadRequest(rw.Reader)
			if err != nil {
				return
			}
			r.Body.Close()
			if r.URL.Path != "/generate_204" || r.Method != http.MethodGet {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 204 No Content\r\n\r\n")
			_ = rw.Flush()
		}
	}))
	defer origin.Close()
	port, stopNode := startXrayGRPCTestNode(t, ctx, xray, id, cert, key, origin.Listener.Addr().(*net.TCPAddr).Port)
	defer stopNode()

	base := "vless://" + id + "@127.0.0.1:" + strconv.Itoa(port) + "?encryption=none&security=tls&sni=" + domain
	if _, err := NewXrayGRPCDiagnostic(base+"&type=ws", ""); err == nil {
		t.Fatal("explicit diagnostic must not change any WS measurements")
	}
	for _, mode := range []string{"gun", "multi"} {
		t.Run(mode, func(t *testing.T) {
			raw := base + "&type=grpc&serviceName=diag&alpn=h2&authority=&mode=" + mode
			if _, err := NewXrayGRPCDiagnostic(raw, ""); err != nil {
				t.Fatal(err)
			}
			template, err := vlessGRPCProbeTemplateForCore(raw, "", true)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := xrayProbeStream(template)
			if err != nil {
				t.Fatal(err)
			}
			grpc := stream["grpcSettings"].(map[string]any)
			if (grpc["multiMode"] == true) != (mode == "multi") {
				t.Fatalf("Xray config did not preserve gRPC mode %s", mode)
			}
			// Trust only this ephemeral fixture's certificate.
			stream["tlsSettings"].(map[string]any)["certificates"] = []map[string]any{
				{"usage": "verify", "certificate": strings.Split(strings.TrimSpace(cert), "\n")},
			}
			factory := xrayDiagnosticFactory(template, stream, "")
			tr, stop, err := factory(ctx, netip.MustParseAddr("127.0.0.1"))
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			m, err := MeasureProxyLatencyDetails(ctx, tr, "http://diagnostic.invalid/generate_204")
			if err != nil || m.FirstMS <= 0 || m.ReusedMS <= 0 {
				t.Fatalf("Xray gRPC first/reused measurement: %#v %v", m, err)
			}
		})
	}
}

func startXrayGRPCTestNode(t *testing.T, ctx context.Context, binary, id, cert, key string, httpPort int) (int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	addr := listener.Addr().String()
	_ = listener.Close()
	data, err := json.Marshal(map[string]any{
		"log": map[string]string{"loglevel": "info"},
		"inbounds": []any{map[string]any{
			"listen": "127.0.0.1", "port": port, "protocol": "vless",
			"settings": map[string]any{"decryption": "none", "clients": []map[string]string{{"id": id}}},
			"streamSettings": map[string]any{
				"network": "grpc", "security": "tls",
				"grpcSettings": map[string]string{"serviceName": "diag"},
				"tlsSettings": map[string]any{"alpn": []string{"h2"}, "certificates": []map[string]any{
					{"certificate": strings.Split(strings.TrimSpace(cert), "\n"), "key": strings.Split(strings.TrimSpace(key), "\n")},
				}},
			},
		}},
		"outbounds": []any{map[string]any{
			"protocol": "http",
			"settings": map[string]any{"servers": []map[string]any{{"address": "127.0.0.1", "port": httpPort}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	procCtx, cancel := context.WithCancel(ctx)
	proc := exec.CommandContext(procCtx, binary, "run", "-config", "stdin:")
	proc.Stdin, proc.Stdout, proc.Stderr = bytes.NewReader(data), io.Discard, io.Discard
	if err := proc.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = proc.Wait(); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		if conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond); err == nil {
			_ = conn.Close()
			return port, stop
		}
		select {
		case <-done:
			t.Fatal("Xray TLS test server exited before start")
		case <-time.After(30 * time.Millisecond):
		}
	}
	t.Fatal("Xray TLS test server did not start")
	return 0, stop
}

func TestGRPCForbiddenReadFromPrivateTransport(t *testing.T) {
	reject := &grpcRejections{next: make(chan struct{})}
	tr := &singBoxProbeHTTP{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { reject.record(); return nil, io.EOF },
	}, forbidden: reject}
	m, err := MeasureProxyLatencyDetails(context.Background(), tr, "https://127.0.0.1:1")
	if !errors.Is(err, errGRPCTransportForbidden) || m.BestMS != 0 {
		t.Fatalf("private marker should classify failure without a latency: %#v %v", m, err)
	}
}
