package websiteprobe

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"time"
)

type Task struct {
	ExpectedText string   `json:"expected_text,omitempty"`
	URL          string   `json:"url"`
	IPs          []string `json:"ips"`
	Diagnostics  bool     `json:"diagnostics_v1,omitempty"`
}

type Result struct {
	IP         string      `json:"ip"`
	URL        string      `json:"url"`
	Success    bool        `json:"success"`
	DelayMS    float64     `json:"delay_ms"`
	HTTPStatus int         `json:"http_status"`
	ErrorKind  string      `json:"error_kind"`
	CheckedAt  time.Time   `json:"checked_at"`
	Diagnostic *Diagnostic `json:"-"`
}

func Check(ctx context.Context, ip, target string, dialer *net.Dialer, trust *tls.Config) Result {
	return Task{URL: target}.Check(ctx, ip, dialer, trust)
}

// CheckWithDiagnostics observes the same single request; no separate TLS dial,
// HTTP check or retry is performed. Legacy peers keep the uninstrumented path.
func CheckWithDiagnostics(ctx context.Context, ip, target string, dialer *net.Dialer, trust *tls.Config) Result {
	return Task{URL: target, Diagnostics: true}.Check(ctx, ip, dialer, trust)
}

func (task Task) Check(ctx context.Context, ip string, dialer *net.Dialer, trust *tls.Config) Result {
	target := task.URL
	var trace *phaseTrace
	if task.Diagnostics {
		trace = &phaseTrace{}
	}
	result := Result{IP: ip, URL: target, CheckedAt: time.Now().UTC()}
	if addr, err := netip.ParseAddr(ip); err != nil || !addr.Is4() {
		result.ErrorKind = "http"
		return result
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		result.ErrorKind = "http"
		return result
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	transport := &http.Transport{TLSClientConfig: trust, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if trace != nil {
				trace.enter("tcp_connect")
			}
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, port))
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	if trace != nil {
		ctx = httptrace.WithClientTrace(ctx, trace.hooks())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		result.ErrorKind = "http"
		return result
	}
	started := time.Now()
	response, err := client.Do(request)
	if err == nil {
		defer response.Body.Close()
		result.HTTPStatus = response.StatusCode
		result.Success = response.StatusCode >= 200 && response.StatusCode < 400
		if task.ExpectedText != "" {
			result.Success = response.StatusCode == http.StatusOK
			if result.Success {
				var body []byte
				body, err = io.ReadAll(io.LimitReader(response.Body, 64<<10))
				result.Success = err == nil && bytes.Contains(body, []byte(task.ExpectedText))
			}
		}
	}
	result.DelayMS = min(60000, max(0.01, float64(time.Since(started))/float64(time.Millisecond)))
	if trace != nil {
		result.Diagnostic = trace.finish(!result.Success)
	}
	if err != nil {
		var certificate *tls.CertificateVerificationError
		var network net.Error
		switch {
		case errors.As(err, &certificate):
			result.ErrorKind = "certificate"
			if trace != nil {
				if result.Diagnostic == nil {
					result.Diagnostic = &Diagnostic{}
				}
				result.Diagnostic.X509 = certificateSubtype(certificate)
			}
		case errors.As(err, &network) && network.Timeout():
			result.ErrorKind = "timeout"
		default:
			result.ErrorKind = "connection"
		}
		return result
	}
	if !result.Success {
		result.ErrorKind = "http"
	}
	return result
}
