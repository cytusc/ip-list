package ipguard

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type comparisonTransport func(*http.Request) (*http.Response, error)

func (f comparisonTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStrictPreferredDownloadCountsOnlyFullBodyAndOK(t *testing.T) {
	for _, tc := range []struct {
		status, bytes int
		outcome       string
	}{
		{200, PreferredDownloadBytes, "complete"},
		{200, 3 << 20, "short"},
		{429, 2048, "rate_limited"},
		{302, 2048, "target"},
		{200, 5 << 20, "target"},
	} {
		r := strictPreferredDownload(context.Background(), comparisonTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, ContentLength: int64(tc.bytes), Body: io.NopCloser(strings.NewReader(strings.Repeat("a", tc.bytes)))}, nil
		}), "https://example.invalid/")
		if r.Outcome != tc.outcome || !r.valid() {
			t.Fatalf("status=%d bytes=%d: %#v", tc.status, tc.bytes, r)
		}
		if (tc.outcome == "target" || tc.outcome == "rate_limited") && r.Bytes != 0 {
			t.Fatal("non-comparable reply should not consume body")
		}
	}
}

func TestPreferredDownloadEvidence(t *testing.T) {
	pass := PreferredDownloadSample{Status: 200, Bytes: PreferredDownloadBytes, DurationMS: 4000, Outcome: "complete"}
	slow := pass
	slow.DurationMS++
	incomplete := PreferredDownloadSample{Status: 200, Bytes: 3 << 20, DurationMS: 4000, Outcome: "short"}
	for _, tc := range []struct {
		samples []PreferredDownloadSample
		want    string
	}{
		{[]PreferredDownloadSample{pass, pass}, downloadPass},
		{[]PreferredDownloadSample{pass, slow}, downloadSlow},
		{[]PreferredDownloadSample{pass, incomplete}, downloadIncomplete},
		{[]PreferredDownloadSample{pass}, downloadUnknown},
		{[]PreferredDownloadSample{pass, {Status: 429, DurationMS: 1, Outcome: "rate_limited"}}, downloadUnknown},
	} {
		if got := downloadEvidence(tc.samples); got != tc.want {
			t.Fatalf("want %s, got %s: %#v", tc.want, got, tc.samples)
		}
	}
}

func TestStrictPreferredDownloadRejectsExtraChunkedBytes(t *testing.T) {
	for _, size := range []int{PreferredDownloadBytes, PreferredDownloadBytes + 1} {
		r := strictPreferredDownload(context.Background(), comparisonTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", size)))}, nil
		}), "https://example.invalid/")
		if (r.Outcome == "complete") != (size == PreferredDownloadBytes) || !r.valid() {
			t.Fatalf("size=%d: %#v", size, r)
		}
	}
}

func TestPreferredDownloadAPI(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	t.Setenv("PREFERRED_DOWNLOAD_COMPARE", "1")
	raw := vmessFixture("hk.example.org")
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+raw+`"}`)
	telecomToken := strings.Repeat("a", 40)
	var tv, uv string
	for i, id := range []*string{&tv, &uv} {
		token := telecomToken
		name := "SECONDARY"
		if i == 1 {
			token = strings.Repeat("b", 40)
			name = "PRIMARY"
		}
		if err := a.db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text`,
			name, probeTokenHash(token)).Scan(id); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PING_TIER_"+name+"_PROBE_ID", *id)
	}
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country) VALUES('1.1.1.1','HK'),('8.8.8.8','HK')`); err != nil {
		t.Fatal(err)
	}
	verifyPreferredPool(t, a)
	if _, err := a.db.Exec(ctx, `INSERT INTO route_quality(probe_id,ip,protocol,node_hash,measured_at,http_204_at,paired,
 ping_p50_ms,ping_p95_ms,urltest_p50_ms,urltest_p95_ms,gap_p50_ms,gap_p95_ms,downloads)
 SELECT $1,ip,'vmess',encode(sha256(convert_to($2,'UTF8')),'hex'),now(),now(),5,30,32,110,120,80,90,0 FROM available_ip_snapshot`,
		tv, raw); err != nil {
		t.Fatal(err)
	}
	a.publishedNodesPath = filepath.Join(t.TempDir(), "preferred.json")
	published, _ := json.Marshal(map[string]any{
		"verified_at": time.Now().Add(-time.Second),
		"nodes":       map[string]any{"vmess": map[string]any{"HK": map[string]string{"telecom": "1.1.1.1"}}},
	})
	if err := os.WriteFile(a.publishedNodesPath, published, 0600); err != nil {
		t.Fatal(err)
	}
	handler := a.InternalHandler()
	call := func(action, token string, payload any, status int) []byte {
		t.Helper()
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/probe-agent/urltest/compare/"+action+"?protocol=vmess", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d (%s)", action, w.Code, status, w.Body.String())
		}
		return w.Body.Bytes()
	}
	call("claim", "not-authorized", nil, 401)
	var task PreferredDownloadTask
	if err := json.Unmarshal(call("claim", telecomToken, nil, 200), &task); err != nil || task.ID == "" ||
		task.IPs != [2]string{"1.1.1.1", "8.8.8.8"} {
		t.Fatal("invalid comparison claim", err, task.IPs)
	}
	partial := PreferredDownloadSample{Status: 200, Bytes: 3 << 20, DurationMS: 1200, Outcome: "short"}
	full := PreferredDownloadSample{Status: 200, Bytes: PreferredDownloadBytes, DurationMS: 2100, Outcome: "complete"}
	report := PreferredDownloadReport{ID: task.ID, Samples: []PreferredDownloadSample{partial, full, full, partial}}
	call("results", telecomToken, report, 200)
	call("results", telecomToken, report, 200)
	report.Samples[0] = full
	call("results", telecomToken, report, 409)
	var exhausted PreferredDownloadTask
	if err := json.Unmarshal(call("claim", telecomToken, nil, 200), &exhausted); err != nil || exhausted.ID != "" {
		t.Fatal("crossed daily comparison budget", err)
	}
}
