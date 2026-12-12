package websiteprobe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestPinnedHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com:"+r.URL.Query().Get("port") || r.TLS.ServerName != "example.com" {
			t.Errorf("Host=%s SNI=%s", r.Host, r.TLS.ServerName)
		}
		if r.URL.Path == "/error" {
			w.WriteHeader(503)
			return
		}
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "https://unreachable.invalid/")
			w.WriteHeader(302)
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("site title"))
	}))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	for _, expected := range []string{"site title", "wrong title"} {
		task := Task{URL: "https://example.com:" + parsed.Port() + "/ok?port=" + parsed.Port(), ExpectedText: expected, Diagnostics: true}
		got := task.Check(context.Background(), "127.0.0.1", &net.Dialer{}, &tls.Config{RootCAs: roots})
		if got.Success != (expected == "site title") || (!got.Success && got.ErrorKind != "http") {
			t.Fatalf("expected=%s result=%+v", expected, got)
		}
	}
	for _, test := range []struct {
		path    string
		trust   *tls.Config
		success bool
		kind    string
		status  int
	}{
		{"/ok", &tls.Config{RootCAs: roots}, true, "", 200},
		{"/error", &tls.Config{RootCAs: roots}, false, "http", 503},
		{"/redirect", &tls.Config{RootCAs: roots}, true, "", 302},
		{"/ok", nil, false, "certificate", 0},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		got := Check(ctx, "127.0.0.1", "https://example.com:"+parsed.Port()+test.path+"?port="+parsed.Port(), &net.Dialer{}, test.trust)
		cancel()
		if got.Success != test.success || got.ErrorKind != test.kind || got.HTTPStatus != test.status {
			t.Fatalf("%s: %+v", test.path, got)
		}
	}
}

func TestHTTPSHostnameMismatchAndTimeout(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got := Check(ctx, "127.0.0.1", "https://wrong.invalid:"+parsed.Port(), &net.Dialer{}, &tls.Config{RootCAs: roots})
	if got.ErrorKind != "certificate" || got.Success {
		t.Fatalf("mismatch: %+v", got)
	}
	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	got = Check(ctx, "127.0.0.1", server.URL, &net.Dialer{}, nil)
	if got.ErrorKind != "timeout" || got.Success {
		t.Fatalf("timeout: %+v", got)
	}
}
