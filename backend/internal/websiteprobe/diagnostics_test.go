package websiteprobe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestDiagnosticTLSVerificationAndNoSensitiveValues(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(200) }))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	root := x509.NewCertPool()
	root.AddCert(server.Certificate())
	for _, tc := range []struct {
		name, host string
		roots      *x509.CertPool
		cert       string
	}{
		{"hostname", "private-identity.invalid", root, "hostname_mismatch"},
		{"authority", "example.com", x509.NewCertPool(), "unknown_authority"},
		{"trusted", "example.com", root, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			got := CheckWithDiagnostics(ctx, "127.0.0.1", "https://"+tc.host+":"+u.Port()+"/private-path", &net.Dialer{}, &tls.Config{RootCAs: tc.roots})
			if tc.cert == "" {
				if !got.Success || got.DelayMS <= 0 || got.HTTPStatus != 200 || got.Diagnostic != nil {
					t.Fatal("trusted TLS changed or unnecessary failure metadata allocated")
				}
				return
			}
			if got.Diagnostic == nil || got.Diagnostic.ElapsedMS == nil || got.Diagnostic.X509 != tc.cert {
				t.Fatalf("diagnostic=%+v", got.Diagnostic)
			}
			diag, _ := json.Marshal(got.Diagnostic)
			if strings.Contains(string(diag), tc.host) || strings.Contains(string(diag), "private-path") || strings.Contains(string(diag), "127.0.0.1") {
				t.Fatal("sensitive diagnostic")
			}
			if got.ErrorKind != "certificate" || got.Success || got.HTTPStatus != 0 || got.Diagnostic.Phase != "tls_handshake" {
				t.Fatal("failed verification bypassed or misclassified")
			}
		})
	}
	if requests.Load() != 1 {
		t.Fatalf("wanted only the trusted GET, got %d", requests.Load())
	}
}

func TestDiagnosticDistinctNetworkStages(t *testing.T) {
	t.Run("connect rejected", func(t *testing.T) {
		d := &net.Dialer{Control: func(_, _ string, _ syscall.RawConn) error { return errors.New("not allowed by test") }}
		got := CheckWithDiagnostics(context.Background(), "127.0.0.1", "https://example.com/", d, nil)
		if got.ErrorKind != "connection" || got.Diagnostic == nil || got.Diagnostic.Phase != "tcp_connect" {
			t.Fatalf("kind=%s diagnostic=%+v", got.ErrorKind, got.Diagnostic)
		}
	})
	t.Run("tls peer silent", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		done := make(chan struct{})
		defer close(done)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				defer c.Close()
				<-done
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		got := CheckWithDiagnostics(ctx, "127.0.0.1", "https://"+ln.Addr().String(), &net.Dialer{}, nil)
		assertTimeoutPhase(t, got, "tls_handshake")
	})
	t.Run("waiting on HTTP response", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { requests.Add(1); <-r.Context().Done() }))
		defer srv.Close()
		root := x509.NewCertPool()
		root.AddCert(srv.Certificate())
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		got := CheckWithDiagnostics(ctx, "127.0.0.1", srv.URL, &net.Dialer{}, &tls.Config{RootCAs: root})
		assertTimeoutPhase(t, got, "response_wait")
		if requests.Load() != 1 {
			t.Fatal("extra or missing request")
		}
	})
	t.Run("observed HTTP error vs legacy", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		trust := &tls.Config{RootCAs: roots}
		legacy := Check(ctx, "127.0.0.1", srv.URL, &net.Dialer{}, trust)
		got := CheckWithDiagnostics(ctx, "127.0.0.1", srv.URL, &net.Dialer{}, trust)
		if legacy.Diagnostic != nil || legacy.ErrorKind != "http" || got.ErrorKind != legacy.ErrorKind || got.HTTPStatus != 403 || legacy.HTTPStatus != got.HTTPStatus || got.Diagnostic == nil || got.Diagnostic.Phase != "response_headers" || calls.Load() != 2 {
			t.Fatal("HTTP outcome, optional diagnostics or number of requests changed")
		}
	})
	t.Run("before network", func(t *testing.T) {
		got := CheckWithDiagnostics(context.Background(), "127.0.0.1", "http://invalid/", &net.Dialer{}, nil)
		if got.ErrorKind != "http" || got.Diagnostic != nil {
			t.Fatal("unobserved phase must remain unknown")
		}
	})
}
func assertTimeoutPhase(t *testing.T, got Result, phase string) {
	t.Helper()
	if got.ErrorKind != "timeout" || got.Diagnostic == nil || got.Diagnostic.Phase != phase || got.Diagnostic.ElapsedMS == nil || *got.Diagnostic.ElapsedMS < 1 || *got.Diagnostic.ElapsedMS > 60000 || got.Diagnostic.X509 != "" {
		t.Fatalf("want timeout %s; got %s %+v", phase, got.ErrorKind, got.Diagnostic)
	}
}

func TestDiagnosticCertReasonsAndLateCallbacks(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{x509.CertificateInvalidError{Reason: x509.Expired}, "validity_period"},
		{x509.CertificateInvalidError{Reason: x509.IncompatibleUsage}, "invalid_certificate"},
		{x509.SystemRootsError{}, "system_roots"},
		{errors.New("SECRET certificate subject"), "other"},
	} {
		if got := certificateSubtype(&tls.CertificateVerificationError{Err: tc.err}); got != tc.want {
			t.Errorf("want %s got %s", tc.want, got)
		}
	}
	var trace phaseTrace
	trace.enter("response_headers")
	trace.enter("response_wait")
	trace.started = time.Now().Add(-2 * time.Hour)
	diag := trace.finish(true)
	trace.enter("tcp_connect")
	if diag.Phase != "response_headers" || *diag.ElapsedMS != 60000 || trace.phase != "response_headers" {
		t.Fatal("out-of-order/late callback or unbounded timing")
	}
}

func TestDiagnosticBoundedWireAndUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		features string
		ok       bool
	}{{"", false}, {"prewebsite-diagnostics-v1", false}, {"website-diagnostics-v11", false}, {"x, website-diagnostics-v1 ", true}} {
		if SupportsDiagnostics(tc.features) != tc.ok {
			t.Fatalf("bad negotiation %q", tc.features)
		}
	}
	v := 60000
	item := Result{ErrorKind: "certificate", Diagnostic: &Diagnostic{Phase: "response_headers", X509: "invalid_certificate", ElapsedMS: &v}}
	rows := make([]Result, DiagnosticsBatchLimit)
	for i := range rows {
		rows[i] = item
	}
	header := EncodeDiagnostics(rows)
	if len(header) == 0 || len(header) > maxDiagnosticsBytes {
		t.Fatal("maximum valid batch must fit")
	}
	if got := DecodeDiagnostics(header, rows); len(got) != len(rows) || *got[0].ElapsedMS != v {
		t.Fatal("lost valid maximum batch")
	}
	if EncodeDiagnostics(append(rows, item)) != "" {
		t.Fatal("oversized positional sidecar")
	}
	if out := DecodeDiagnostics(`[{"phase":"tls_handshake","x509":"secret!!!"}]`, rows[:1]); out[0].ElapsedMS != nil || out[0].X509 != "" {
		t.Fatal("absent elapsed or untrusted subtype converted into data")
	}
	if got := DecodeDiagnostics(`[{"phase":"tcp_connect","ms":0,"x509":"hostname_mismatch"}]`, []Result{{ErrorKind: "timeout"}}); got[0].ElapsedMS == nil || *got[0].ElapsedMS != 0 || got[0].X509 != "" {
		t.Fatal("measured zero vs absent or certificate on timeout")
	}
	for _, bad := range []string{"", "[]", "not-json", strings.Repeat("s", maxDiagnosticsBytes+1)} {
		if DecodeDiagnostics(bad, rows[:1]) != nil {
			t.Fatal("bad sidecar changed unknown")
		}
	}
	if got := DecodeDiagnostics(`[{"phase":"private hostname","ms":-1,"x509":"secret!!!"}]`, rows[:1]); got[0] != nil {
		t.Fatal("raw input not stripped")
	}
	succ := Result{Success: true, Diagnostic: item.Diagnostic}
	if EncodeDiagnostics([]Result{succ}) != "" {
		t.Fatal("unexpected success-only metadata")
	}
}
