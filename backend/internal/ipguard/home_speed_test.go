package ipguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHomeSelectorReferenceClaimAndRead(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	raw := vmessFixture("hk.example.org")
	t.Setenv("URLTEST_VMESS_NODES", `{"HK":"`+raw+`"}`)
	t.Setenv("PREFERRED_DOWNLOAD_COMPARE", "1")
	var ids [3]string
	tokens := [3]string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)}
	for i := range ids {
		if err := a.db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text`,
			fmt.Sprintf("probe-%d", i), probeTokenHash(tokens[i])).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", ids[0])
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", ids[1])
	t.Setenv("HOME_SELECTOR_REFERENCE_PROBE_ID", ids[2])
	refToken := strings.Repeat("r", 40)
	t.Setenv("HOME_SELECTOR_REFERENCE_TOKEN_HASH", fmt.Sprintf("%x", probeTokenHash(refToken)))
	t.Setenv("HOME_SELECTOR_REFERENCE_INTERFACE", "ens5")
	tpl := strings.Repeat("f", 64)
	t.Setenv("HOME_SELECTOR_SPEED_MAPPING", fmt.Sprintf(`[{"group_key":"vmess-HK","probe_id":"%s","node_hash":"%x","template":"%s"}]`,
		ids[2], sha256.Sum256([]byte(raw)), tpl))
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip,country) VALUES('1.1.1.1','HK'),('8.8.8.8','HK')`); err != nil {
		t.Fatal(err)
	}
	pairReader := func(context.Context, string, time.Time) map[string][2]string {
		return map[string][2]string{"HK": {"1.1.1.1", "8.8.8.8"}}
	}
	makeRequest := func(suffix, token string, payload any) *http.Request {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest("POST", "/probe-agent/urltest/compare/"+suffix+"?protocol=vmess", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}
	claim := func(token string) PreferredDownloadTask {
		t.Helper()
		w := httptest.NewRecorder()
		a.claimPreferredDownloadWithPairs(w, makeRequest("claim", token, nil), pairReader)
		var task PreferredDownloadTask
		if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil || w.Code != 200 {
			t.Fatalf("claim HTTP %d: %s", w.Code, w.Body.String())
		}
		return task
	}
	for _, token := range tokens {
		if got := claim(token); got.ID != "" {
			t.Fatal("home or telecom could claim reference download")
		}
	}
	task := claim(refToken)
	if task.ID == "" || task.Interface != "ens5" || task.IPs != [2]string{"1.1.1.1", "8.8.8.8"} {
		t.Fatalf("expected exact home pair, got %v", task.IPs)
	}
	sample := PreferredDownloadSample{Status: 200, Bytes: PreferredDownloadBytes, DurationMS: 2200, Outcome: "complete"}
	w := httptest.NewRecorder()
	a.reportPreferredDownload(w, makeRequest("results", refToken, PreferredDownloadReport{
		ID: task.ID, Samples: []PreferredDownloadSample{sample, sample, sample, sample},
	}))
	if w.Code != 200 {
		t.Fatalf("report HTTP %d: %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	a.homeSelectorSpeed(w, httptest.NewRequest("GET", "/home-selector/speed", nil))
	var result struct {
		Carrier string `json:"carrier"`
		Trials  []struct {
			Template string                    `json:"template"`
			Samples  []PreferredDownloadSample `json:"samples"`
		} `json:"trials"`
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || w.Code != 200 || result.Carrier != "external_reference" ||
		len(result.Trials) != 1 || result.Trials[0].Template != tpl || len(result.Trials[0].Samples) != 4 {
		t.Fatalf("invalid feed HTTP %d: %s", w.Code, w.Body.String())
	}
	if got := claim(refToken); got.ID != "" {
		t.Fatal("reference comparison repeated the same protocol within the daily budget")
	}
}
