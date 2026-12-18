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
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
)

var ErrDiagnosticInterface = errors.New("invalid diagnostic interface")

// NewXrayGRPCDiagnostic is intentionally not called by any scheduler or
// download path. The caller must explicitly select Xray for this one template.
func NewXrayGRPCDiagnostic(raw, iface string) (URLTestProbeFactory, error) {
	template, err := vlessGRPCProbeTemplateForCore(raw, iface, true)
	if err != nil {
		return nil, err
	}
	stream, err := xrayProbeStream(template)
	if err != nil {
		return nil, err
	}
	source, err := diagnosticIPv4(iface)
	if err != nil {
		return nil, err
	}
	return xrayDiagnosticFactory(template, stream, source), nil
}

func diagnosticIPv4(iface string) (string, error) {
	source := ""
	if iface != "" {
		adapter, err := net.InterfaceByName(iface)
		if err != nil || adapter.Flags&net.FlagUp == 0 || adapter.Flags&net.FlagLoopback != 0 {
			return "", ErrDiagnosticInterface
		}
		addrs, err := adapter.Addrs()
		if err != nil {
			return "", ErrDiagnosticInterface
		}
		for _, candidate := range addrs {
			ip, _, _ := strings.Cut(candidate.String(), "/")
			if v, e := netip.ParseAddr(ip); e == nil && v.Is4() && v.IsGlobalUnicast() && !v.IsLinkLocalUnicast() {
				source = v.String()
				break
			}
		}
		if source == "" {
			return "", ErrDiagnosticInterface
		}
	}
	return source, nil
}

func xrayDiagnosticFactory(template, stream map[string]any, source string) URLTestProbeFactory {
	return func(ctx context.Context, ip netip.Addr) (http.RoundTripper, func(), error) {
		port, err := strconv.Atoi(fmt.Sprint(template["port"]))
		if err != nil || port < 1 || port > 65535 || !ip.Is4() {
			return nil, nil, errors.New("invalid Xray diagnostic destination")
		}
		out := xrayOutbound(template, ip, port, stream)
		if source != "" {
			out["sendThrough"] = source
		}
		return startXrayDiagnostic(ctx, out)
	}
}

func startXrayDiagnostic(ctx context.Context, out map[string]any) (*http.Transport, func(), error) {
	// Xray does not report an OS-assigned port with listen:0. Reserve a port
	// briefly, then wait for this private child to attest it owns the port
	// before using its authenticated SOCKS listener.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	addr := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	var secret [24]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return nil, nil, err
	}
	password := hex.EncodeToString(secret[:])
	data, err := json.Marshal(map[string]any{
		"log": map[string]string{"loglevel": "info"},
		"inbounds": []any{map[string]any{
			"listen": "127.0.0.1", "port": port, "protocol": "socks",
			"settings": map[string]any{"auth": "password", "accounts": []map[string]string{{"user": "measure", "pass": password}}},
		}},
		"outbounds": []any{out},
	})
	if err != nil {
		return nil, nil, err
	}
	procCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(procCtx, env("XRAY_BIN", "xray"), "run", "-config", "stdin:")
	cmd.Stdin = bytes.NewReader(data)
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		cancel()
		_ = reader.Close()
		_ = writer.Close()
		return nil, nil, errors.New("cannot start Xray: check XRAY_BIN")
	}
	ready, done := make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer reader.Close()
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasSuffix(strings.ToLower(line), "listening tcp on "+addr) {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		}
	}()
	go func() { _ = cmd.Wait(); _ = writer.Close(); close(done) }()
	select {
	case <-ready:
		transport := &http.Transport{
			Proxy:              http.ProxyURL(&url.URL{Scheme: "socks5", Host: addr, User: url.UserPassword("measure", password)}),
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
		return nil, nil, errors.New("Xray did not start the diagnostic listener")
	}
}
