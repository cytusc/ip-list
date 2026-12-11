package ipguard

import (
	"encoding/json"
	"log"
	"sync"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

// Fixed vocabulary only; never a target, certificate, raw error or probe ID.
// Counts represent accepted failure reports (not unique rows or DNS decisions).
type websitePhaseStats struct {
	Count int64 `json:"count"`
	Timed int64 `json:"timed"`
	SumMS int64 `json:"sum_ms"`
	MaxMS *int  `json:"max_ms,omitempty"`
}
type websiteDiagnosticSummary struct {
	Failures int64                        `json:"failures"`
	Phases   map[string]websitePhaseStats `json:"outcome_last_phase"`
	X509     map[string]int64             `json:"x509"`
}

func (s *websiteDiagnosticSummary) add(item websiteprobe.Result, diag *websiteprobe.Diagnostic) {
	if item.Success {
		return
	}
	switch item.ErrorKind {
	case "certificate", "timeout", "connection", "http":
	default:
		return
	}
	phase, cert := "unknown", "unknown"
	if diag != nil {
		if diag.Phase != "" {
			phase = diag.Phase
		}
		if diag.X509 != "" {
			cert = diag.X509
		}
	}
	if s.Phases == nil {
		s.Phases = map[string]websitePhaseStats{}
		s.X509 = map[string]int64{}
	}
	s.Failures++
	if item.ErrorKind == "certificate" {
		s.X509[cert]++
	}
	key := item.ErrorKind + "/" + phase
	stats := s.Phases[key]
	stats.Count++
	if diag != nil && diag.ElapsedMS != nil {
		ms := *diag.ElapsedMS
		stats.Timed++
		stats.SumMS += int64(ms)
		if stats.MaxMS == nil || ms > *stats.MaxMS {
			stats.MaxMS = &ms
		}
	}
	s.Phases[key] = stats
}

// All worker HTTP handlers share one bounded diagnostic window per process.
var processWebsiteDiagnostics websiteDiagnosticLog

type websiteDiagnosticLog struct {
	mu     sync.Mutex
	window *websiteDiagnosticSummary
}

// At most one pending timer and one bounded log line per minute per process.
// Even a final quiet window is emitted without polling or issuing any request.
func (l *websiteDiagnosticLog) record(items []websiteprobe.Result, header string) {
	hasFailure := false
	for _, item := range items {
		if !item.Success {
			hasFailure = true
			break
		}
	}
	if !hasFailure {
		return
	}
	diag := websiteprobe.DecodeDiagnostics(header, items)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.window == nil {
		l.window = &websiteDiagnosticSummary{}
		time.AfterFunc(time.Minute, l.flush)
	}
	for i, item := range items {
		var d *websiteprobe.Diagnostic
		if diag != nil {
			d = diag[i]
		}
		l.window.add(item, d)
	}
}
func (l *websiteDiagnosticLog) flush() {
	l.mu.Lock()
	window := l.window
	l.window = nil
	l.mu.Unlock()
	if window != nil && window.Failures > 0 {
		data, _ := json.Marshal(window)
		log.Printf("website_probe_diagnostics window=60s %s", data)
	}
}
