package ipguard

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const cloudProbeTarget = "https://www.gstatic.com/generate_204"

func singBoxOutbound(template map[string]any, ip netip.Addr, iface string) (map[string]any, error) {
	port, err := strconv.Atoi(fmt.Sprint(template["port"]))
	if !ip.IsValid() || err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid sing-box candidate or port")
	}
	out := map[string]any{"type": template["type"], "server": ip.String(), "server_port": port}
	switch template["type"] {
	case "vless":
		out["uuid"] = template["uuid"]
	case "vmess":
		out["uuid"], out["alter_id"], out["security"] = template["uuid"], template["alterId"], template["cipher"]
		if out["security"] == nil {
			out["security"] = "auto"
		}
		if out["alter_id"] == nil {
			delete(out, "alter_id")
		}
	case "trojan":
		out["password"] = template["password"]
	default:
		return nil, errors.New("unsupported sing-box probe protocol")
	}
	if packet, ok := template["packet-encoding"]; ok {
		out["packet_encoding"] = packet
	}
	if template["tls"] == true {
		config := map[string]any{"enabled": true, "server_name": template["servername"]}
		if alpn := template["alpn"]; alpn != nil {
			config["alpn"] = alpn
		}
		if fp, _ := template["client-fingerprint"].(string); fp != "" && fp != "none" {
			config["utls"] = map[string]any{"enabled": true, "fingerprint": fp}
		}
		out["tls"] = config
	}
	switch template["network"] {
	case nil, "", "tcp":
	case "grpc":
		opts, _ := template["grpc-opts"].(map[string]any)
		transport := map[string]any{"type": "grpc"}
		if service, ok := opts["grpc-service-name"].(string); ok {
			transport["service_name"] = service
		}
		out["transport"] = transport
	case "ws":
		opts, _ := template["ws-opts"].(map[string]any)
		headers, _ := opts["headers"].(map[string]any)
		transport := map[string]any{"type": "ws", "path": opts["path"]}
		if opts["v2ray-http-upgrade"] == true {
			transport["type"] = "httpupgrade"
			if host, ok := headers["Host"].(string); ok {
				transport["host"] = host
			}
		} else {
			if len(headers) != 0 {
				transport["headers"] = headers
			}
			if size, ok := opts["max-early-data"]; ok {
				transport["max_early_data"] = size
				transport["early_data_header_name"] = opts["early-data-header-name"]
			}
		}
		out["transport"] = transport
	default:
		return nil, errors.New("unsupported sing-box probe transport")
	}
	if iface == "" {
		iface = env("PROBE_INTERFACE", "")
	}
	if iface != "" {
		out["bind_interface"] = iface
	}
	return out, nil
}

func singBoxBinary() string {
	if path := env("SING_BOX_BIN", ""); path != "" {
		return path
	}
	if path, err := exec.LookPath("sing-box"); err == nil {
		return path
	}
	return "/usr/local/bin/sing-box"
}

func MeasureProxyURLTest(ctx context.Context, transport http.RoundTripper, target string) (int, error) {
	return realProxyLatency(ctx, transport, target)
}

// Give sing-box an OS-assigned loopback port. Authenticate the SOCKS inbound
// and never log its output or put node credentials in arguments or files.
func startSingBox(ctx context.Context, outbound map[string]any) (*http.Transport, func(), error) {
	var secret [24]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, nil, err
	}
	password := hex.EncodeToString(secret[:])
	config, err := json.Marshal(map[string]any{
		"log": map[string]any{"level": "info", "disabled": false},
		"inbounds": []any{map[string]any{"type": "socks", "listen": "127.0.0.1",
			"users": []map[string]string{{"username": "measure", "password": password}}}},
		"outbounds": []any{outbound},
	})
	if err != nil {
		return nil, nil, err
	}
	processCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(processCtx, singBoxBinary(), "run", "-c", "stdin")
	cmd.Stdin = bytes.NewReader(config)
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		cancel()
		reader.Close()
		writer.Close()
		return nil, nil, errors.New("cannot start sing-box: check SING_BOX_BIN")
	}
	portReady := make(chan string, 1)
	go func() {
		defer reader.Close()
		scanner := bufio.NewScanner(reader)
		ready := false
		for scanner.Scan() {
			const marker = "tcp server started at 127.0.0.1:"
			if _, port, ok := strings.Cut(scanner.Text(), marker); ok && !ready {
				if n, err := strconv.Atoi(strings.TrimSpace(port)); err == nil && n > 0 && n <= 65535 {
					ready = true
					portReady <- strconv.Itoa(n)
				}
			}
		}
	}()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); writer.Close(); close(done) }()
	select {
	case port := <-portReady:
		transport := &http.Transport{
			Proxy:              http.ProxyURL(&url.URL{Scheme: "socks5", Host: "127.0.0.1:" + port, User: url.UserPassword("measure", password)}),
			TLSClientConfig:    &tls.Config{MinVersion: tls.VersionTLS12},
			DisableCompression: true, MaxIdleConnsPerHost: 1,
		}
		return transport, func() { transport.CloseIdleConnections(); cancel(); <-done }, nil
	case <-ctx.Done():
		cancel()
		<-done
		return nil, nil, ctx.Err()
	case <-done:
		cancel()
		return nil, nil, errors.New("sing-box exited before opening the measurement socket")
	}
}

func singBoxProbeTransport(ctx context.Context, template map[string]any, ip netip.Addr, iface string) (*http.Transport, func(), error) {
	outbound, err := singBoxOutbound(template, ip, iface)
	if err != nil {
		return nil, nil, err
	}
	return startSingBox(ctx, outbound)
}

// Allow HTTP connection reuse like v2rayN and take the smaller successful
// sample. RoundTrip does not follow redirects or use the system proxy.
func realProxyLatency(ctx context.Context, transport http.RoundTripper, target string) (best int, err error) {
	for i := 0; i < 2; i++ {
		if i != 0 {
			select {
			case <-ctx.Done():
				if best > 0 {
					return best, nil
				}
				return 0, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if reqErr != nil {
			return 0, reqErr
		}
		start := time.Now()
		response, sampleErr := transport.RoundTrip(req)
		if sampleErr == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusNoContent {
				delay := max(1, int(time.Since(start).Milliseconds()))
				if best == 0 || delay < best {
					best = delay
				}
			} else {
				sampleErr = fmt.Errorf("latency target returned HTTP %d instead of 204", response.StatusCode)
			}
		}
		err = sampleErr
	}
	if best > 0 {
		return best, nil
	}
	return 0, err
}
