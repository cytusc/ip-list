package websiteprobe

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"
)

// Diagnostics are advisory. They are never encoded in Result JSON: an older
// strict receiver must accept the original body even if rolled back mid-round.
const DiagnosticsFeature = "website-diagnostics-v1"
const DiagnosticsHeader = "X-Website-Probe-Diagnostics"
const DiagnosticsBatchLimit = 32
const maxDiagnosticsBytes = 3072

type Diagnostic struct {
	Phase     string `json:"phase,omitempty"`
	ElapsedMS *int   `json:"ms,omitempty"` // since entering the last observed phase, not total request latency
	X509      string `json:"x509,omitempty"`
}

func SupportsDiagnostics(features string) bool {
	for token := range strings.SplitSeq(features, ",") {
		if strings.TrimSpace(token) == DiagnosticsFeature {
			return true
		}
	}
	return false
}

// httptrace callbacks may run from another goroutine, even after Do returns.
// Mark only phases actually reached. A timeout before dialing has no phase.
type phaseTrace struct {
	mu      sync.Mutex
	phase   string
	started time.Time
	done    bool
}

func phaseRank(phase string) int {
	switch phase {
	case "tcp_connect":
		return 1
	case "tls_handshake":
		return 2
	case "request_write":
		return 3
	case "response_wait":
		return 4
	case "response_headers":
		return 5
	default:
		return 0
	}
}

func (p *phaseTrace) enter(phase string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done && phaseRank(phase) > phaseRank(p.phase) {
		p.phase, p.started = phase, time.Now()
	}
}

func (p *phaseTrace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		TLSHandshakeStart: func() { p.enter("tls_handshake") },
		GotConn:           func(httptrace.GotConnInfo) { p.enter("request_write") },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				p.enter("response_wait")
			}
		},
		GotFirstResponseByte: func() { p.enter("response_headers") },
	}
}

func (p *phaseTrace) finish(captureFailure bool) *Diagnostic {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	if !captureFailure || p.started.IsZero() {
		return nil
	}
	ms := int(min(int64(60000), max(int64(0), time.Since(p.started).Milliseconds())))
	return &Diagnostic{Phase: p.phase, ElapsedMS: &ms}
}

func certificateSubtype(err error) string {
	var host x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var roots x509.SystemRootsError
	switch {
	case errors.As(err, &host):
		return "hostname_mismatch"
	case errors.As(err, &authority):
		return "unknown_authority"
	case errors.As(err, &invalid):
		// Go uses this typed reason for expired and not-yet-valid certificates.
		if invalid.Reason == x509.Expired {
			return "validity_period"
		}
		return "invalid_certificate"
	case errors.As(err, &roots):
		return "system_roots"
	default:
		return "other"
	}
}

func (d *Diagnostic) normalized(kind string) *Diagnostic {
	if d == nil {
		return nil
	}
	out := &Diagnostic{}
	if phaseRank(d.Phase) > 0 {
		out.Phase = d.Phase
		if d.ElapsedMS != nil && *d.ElapsedMS >= 0 && *d.ElapsedMS <= 60000 {
			out.ElapsedMS = d.ElapsedMS
		}
	}
	if kind == "certificate" {
		switch d.X509 {
		case "hostname_mismatch", "unknown_authority", "validity_period", "invalid_certificate", "system_roots", "other":
			out.X509 = d.X509
		}
	}
	if out.Phase == "" && out.X509 == "" {
		return nil
	}
	return out
}

// Failure details are positionally paired with the already authenticated result
// body. A new probe sends these only after the targets response opted in. An
// absent, stripped or invalid header cannot invalidate the regular results.
func EncodeDiagnostics(items []Result) string {
	if len(items) == 0 || len(items) > DiagnosticsBatchLimit {
		return ""
	}
	rows := make([]*Diagnostic, len(items))
	have := false
	for i, item := range items {
		if !item.Success {
			rows[i] = item.Diagnostic.normalized(item.ErrorKind)
			have = have || rows[i] != nil
		}
	}
	if !have {
		return ""
	}
	b, err := json.Marshal(rows)
	if err != nil || len(b) > maxDiagnosticsBytes {
		return ""
	}
	return string(b)
}

func DecodeDiagnostics(value string, items []Result) []*Diagnostic {
	if len(value) == 0 || len(value) > maxDiagnosticsBytes || len(items) == 0 || len(items) > DiagnosticsBatchLimit {
		return nil
	}
	var rows []*Diagnostic
	if json.Unmarshal([]byte(value), &rows) != nil || len(rows) != len(items) {
		return nil
	}
	for i, item := range items {
		if item.Success {
			rows[i] = nil
		} else {
			rows[i] = rows[i].normalized(item.ErrorKind)
		}
	}
	return rows
}
