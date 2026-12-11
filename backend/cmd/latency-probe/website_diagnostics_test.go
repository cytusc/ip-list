package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

// The deployed receiver rejects unknown JSON fields, even nested ones. Freeze its
// request contract rather than decoding using the same Result type as the sender.
type legacyWebsiteResult struct {
	IP         string    `json:"ip"`
	URL        string    `json:"url"`
	Success    bool      `json:"success"`
	DelayMS    float64   `json:"delay_ms"`
	HTTPStatus int       `json:"http_status"`
	ErrorKind  string    `json:"error_kind"`
	CheckedAt  time.Time `json:"checked_at"`
}

func TestWebsiteDiagnosticsRollingCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		optsIn, receiverUnderstands, strip bool
	}{
		{"old control does not opt in", false, false, false},
		{"control upgraded between GET and POST", false, true, false},
		{"both upgraded", true, true, false},
		{"control rolled back between GET and POST", true, false, false},
		{"intermediary strips optional header", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gets, posts, checks := 0, 0, 0
			const base = "http://controller.invalid"
			const probeURL = "https://example.invalid/secret-path"
			const ip = "192.0.2.1"
			stamp := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
			client := &http.Client{Transport: websiteTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer "+testWebsiteSecret {
					t.Fatal("missing authentication")
				}
				switch r.Method {
				case http.MethodGet:
					gets++
					if r.URL.Path != "/api/probe-agent/targets" || !websiteprobe.SupportsDiagnostics(r.Header.Get("X-Probe-Features")) {
						t.Fatal("new probe did not offer feature via existing GET")
					}
					field := ""
					if tc.optsIn {
						field = `,"diagnostics_v1":true`
					}
					return websiteTestResponse(200, `{"website":{"url":"`+probeURL+`","ips":["`+ip+`"]`+field+`},"concurrency":1}`)
				case http.MethodPost:
					posts++
					if r.URL.Path != "/api/probe-agent/results" {
						t.Fatalf("unexpected path %s", r.URL.Path)
					}
					defer r.Body.Close()
					var in struct {
						Items []legacyWebsiteResult `json:"website_results"`
					}
					dec := json.NewDecoder(r.Body)
					dec.DisallowUnknownFields()
					if err := dec.Decode(&in); err != nil || len(in.Items) != 1 {
						t.Fatalf("old strict receiver rejected original body: %v", err)
					}
					if dec.Decode(new(any)) != io.EOF {
						t.Fatal("trailing input")
					}
					want := legacyWebsiteResult{IP: ip, URL: probeURL, ErrorKind: "certificate", DelayMS: 13.5, CheckedAt: stamp}
					if in.Items[0] != want {
						t.Fatalf("legacy measurement changed: %+v", in.Items[0])
					}
					meta := r.Header.Get(websiteprobe.DiagnosticsHeader)
					if (meta != "") != tc.optsIn {
						t.Fatal("metadata outside negotiation")
					}
					if tc.strip {
						meta = ""
					}
					if tc.receiverUnderstands {
						got := websiteprobe.DecodeDiagnostics(meta, []websiteprobe.Result{{ErrorKind: in.Items[0].ErrorKind}})
						if tc.optsIn && !tc.strip {
							if len(got) != 1 || got[0] == nil || got[0].Phase != "tls_handshake" || got[0].X509 != "unknown_authority" || got[0].ElapsedMS == nil || *got[0].ElapsedMS != 12 {
								t.Fatal("missing negotiated metadata")
							}
						} else if got != nil {
							t.Fatal("missing evidence invented")
						}
					}
					return websiteTestResponse(200, `{"saved":1}`)
				default:
					t.Fatalf("unexpected method %s", r.Method)
					return nil, nil
				}
			})}
			cfg, err := loadSettings(client, base, testWebsiteSecret)
			if err != nil || cfg.Website == nil || cfg.Website.Diagnostics != tc.optsIn {
				t.Fatalf("settings: %+v %v", cfg, err)
			}
			if err := runWebsiteRound(context.Background(), client, base, testWebsiteSecret, cfg, func(_ context.Context, target string) websiteprobe.Result {
				checks++
				if target != ip {
					t.Fatal("unexpected target")
				}
				ms := 12
				return websiteprobe.Result{IP: target, URL: probeURL, ErrorKind: "certificate", DelayMS: 13.5, CheckedAt: stamp, Diagnostic: &websiteprobe.Diagnostic{Phase: "tls_handshake", X509: "unknown_authority", ElapsedMS: &ms}}
			}); err != nil {
				t.Fatal(err)
			}
			if gets != 1 || posts != 1 || checks != 1 {
				t.Fatalf("extra work: gets %d posts %d checks %d", gets, posts, checks)
			}
		})
	}
}
