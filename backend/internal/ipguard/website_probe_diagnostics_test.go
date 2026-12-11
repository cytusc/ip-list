package ipguard

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"ipguard/backend/internal/websiteprobe"
)

func TestWebsiteDiagnosticsOnlyBoundedAcceptedFailureDimensions(t *testing.T) {
	// A pre-opened window makes this deterministic without starting a clock.
	log := websiteDiagnosticLog{window: &websiteDiagnosticSummary{}}
	const marker = "SENSITIVE-IDENTITY"
	reports := []websiteprobe.Result{
		{Success: true, IP: marker, URL: marker},
		{ErrorKind: "certificate", IP: marker, URL: marker},
		{ErrorKind: "timeout", IP: marker, URL: marker},
		{ErrorKind: "connection", IP: marker, URL: marker},
		{ErrorKind: "http", IP: marker, URL: marker},
	}
	header := `[{"phase":"SENSITIVE-IDENTITY"},{"phase":"tls_handshake","ms":0,"x509":"unknown_authority"},
        {"phase":"response_wait","ms":43,"x509":"SENSITIVE-IDENTITY"},
        {"phase":"SENSITIVE-IDENTITY","ms":-1},{"phase":"response_headers","ms":61000}]`
	var workers sync.WaitGroup
	const rounds = 6
	for range rounds {
		workers.Go(func() { log.record(reports, header) })
	}
	workers.Wait()
	s := log.window
	if s.Failures != 4*rounds || len(s.Phases) != 4 || len(s.X509) != 1 || s.X509["unknown_authority"] != rounds {
		t.Fatalf("unexpected counters: %+v", s)
	}
	for key, ms := range map[string]int{"certificate/tls_handshake": 0, "timeout/response_wait": 43, "connection/unknown": -1, "http/response_headers": -1} {
		v := s.Phases[key]
		if v.Count != rounds {
			t.Fatalf("count %s=%+v", key, v)
		}
		if ms < 0 {
			if v.Timed != 0 || v.MaxMS != nil || v.SumMS != 0 {
				t.Fatalf("invalid timing retained: %s=%+v", key, v)
			}
		} else if v.Timed != rounds || v.MaxMS == nil || *v.MaxMS != ms || v.SumMS != int64(rounds*ms) {
			t.Fatalf("timing %s=%+v", key, v)
		}
	}
	encoded, err := json.Marshal(s)
	if err != nil || strings.Contains(string(encoded), marker) {
		t.Fatal("unfiltered data entered log representation")
	}
	var empty websiteDiagnosticLog
	empty.record(reports[:1], header)
	if empty.window != nil {
		t.Fatal("successful results should not open a window")
	}
}
