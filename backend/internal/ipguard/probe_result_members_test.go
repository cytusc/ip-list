package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ipguard/backend/internal/websiteprobe"
)

// Exercise the POST handlers: ordinary samples filter retired IPs per row,
// whereas a website report with even one bad member is rejected in full.
func TestProbeResultMembershipContracts(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := a.db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const token = "isolated-fixture-result-membership-token"
	exec("INSERT INTO latency_probes(name,token_hash) VALUES('membership',$1)", probeTokenHash(token))
	exec(`INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at)
 VALUES('1.1.1.1',true,10,200,now()),('1.1.1.2',false,0,0,now()),('1.1.1.3',true,10,200,now());
 INSERT INTO available_ip_snapshot(ip) VALUES('8.8.8.8'),('9.9.9.9/24'),('9.9.9.10/24'),('192.0.2.1');
 INSERT INTO ip_blacklist(ip) VALUES('1.1.1.3'),('9.9.9.9'),('9.9.9.10/24'),('8.8.4.6');
 UPDATE dns_settings SET config='{"domain":"example.test","website_enabled":true,"website_url":"https://example.test/"}',
 report='{"records":[{"name":"url.example.test","type":"A","current":["8.8.4.4/32","8.8.4.6"],"desired":["8.8.4.5/24","8.8.8.8"]},{"name":"else.example.test","type":"A","current":["8.8.4.7"]},{"name":"url.example.test","type":"AAAA","desired":["8.8.4.8"]}]}';`)
	handler := a.InternalHandler()
	post := func(body any, code int, saved int) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/probe-agent/results", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("expected %d got %d: %s", code, w.Code, w.Body.String())
		}
		if code == 200 {
			var got struct {
				Saved *int `json:"saved"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Saved == nil || *got.Saved != saved {
				t.Fatalf("saved: %s; want %d", w.Body.String(), saved)
			}
		}
	}
	now := time.Now().UTC()
	submit := func(ips []string, code, saved int) {
		t.Helper()
		var items []websiteprobe.Result
		for _, ip := range ips {
			items = append(items, websiteprobe.Result{IP: ip, URL: "https://example.test/", Success: true, DelayMS: 10, HTTPStatus: 200, CheckedAt: now})
		}
		post(map[string]any{"website_results": items}, code, saved)
	}
	// Blacklisting a /32 does not blacklist an otherwise legitimate masked
	// legacy inet. DNS current and desired records can live outside the snapshot.
	for _, ip := range []string{"8.8.8.8", "8.8.4.4", "8.8.4.5", "9.9.9.9"} {
		submit([]string{ip}, 200, 1)
	}
	submit([]string{"8.8.8.8"}, 200, 1) // acknowledged, not inserted twice
	now = now.Add(time.Second)
	for _, bad := range []string{"8.8.4.6", "8.8.4.7", "8.8.4.8", "8.8.8.8", "9.9.9.10", "192.0.2.1", "1.1.1.1", " 8.8.4.4", "8.8.4.4/32", "invalid", "::ffff:8.8.4.4"} {
		submit([]string{"8.8.8.8", bad}, 422, 0)
	}
	// A corrupt selected DNS report is a server error even for an otherwise
	// valid snapshot host or an invalid submitted address. The public agent
	// must not turn a database/configuration failure into a validation 422.
	for _, value := range []string{`[null]`, `["not-an-inet"]`} {
		exec("UPDATE dns_settings SET report=jsonb_set(report,'{records,0,current}',$1::jsonb)", value)
		submit([]string{"8.8.8.8"}, 503, 0)
		submit([]string{"invalid"}, 503, 0)
	}
	exec("UPDATE dns_settings SET config=jsonb_set(config,'{website_enabled}','false')")
	submit([]string{"invalid"}, 409, 0)
	var count int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM website_probe_results").Scan(&count); err != nil || count != 4 {
		t.Fatalf("partial website write: %d %v", count, err)
	}
	report := func(ips ...string) map[string]any {
		var items []map[string]any
		for _, ip := range ips {
			items = append(items, map[string]any{"ip": ip, "success": true, "delay_ms": 1, "checked_at": now})
		}
		return map[string]any{"results": items}
	}
	mixed := report(" 1.1.1.1 ", "1.1.1.2", "1.1.1.3", "8.8.8.8")
	mixed["batch_id"] = "MEMBERTEST01234567890123456789"
	post(mixed, 200, 1)
	post(mixed, 200, 0)
	post(report("1.1.1.1", " 1.1.1.1 "), 422, 0)
	post(report("1.1.1.2", "8.8.8.8"), 200, 0)
}

func TestWebsiteProbeMasksOnlyForUnresolvedMembers(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip) SELECT inet '11.0.0.0'+i FROM generate_series(1,5000) i;
		ANALYZE available_ip_snapshot`); err != nil {
		t.Fatal(err)
	}
	var keys []string
	if err := a.db.QueryRow(ctx, "SELECT array_agg(host(inet '11.0.0.0'+i) ORDER BY i) FROM generate_series(1,10000) i").Scan(&keys); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Function string `json:"Function Name"`
		Loops    int    `json:"Actual Loops"`
		Plans    []node `json:"Plans"`
	}
	// Under both real prepared modes, a fully admitted batch must never
	// look up speculative inet masks; one missing host ends the whole batch.
	for _, mode := range []string{"force_generic_plan", "force_custom_plan"} {
		for _, tc := range []struct{ n, want int }{{5000, 0}, {10000, 1}} {
			t.Run(fmt.Sprintf("%s/%d", mode, tc.n), func(t *testing.T) {
				tx, err := a.db.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				if _, err = tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode); err != nil {
					t.Fatal(err)
				}
				var raw []byte
				if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE,VERBOSE,FORMAT JSON) "+websiteProbeResultMembersSQL, keys[:tc.n], "https://example.test/").Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var explain []struct{ Plan node }
				if err := json.Unmarshal(raw, &explain); err != nil || len(explain) != 1 {
					t.Fatalf("explain: %v", err)
				}
				visited := false
				var walk func(node)
				walk = func(n node) {
					if n.Function == "generate_series" {
						visited = true
						if n.Loops != tc.want {
							t.Errorf("speculative mask checks = %d, want %d", n.Loops, tc.want)
						}
					}
					for _, child := range n.Plans {
						walk(child)
					}
				}
				walk(explain[0].Plan)
				if !visited {
					t.Error("mask-check plan not found")
				}
			})
		}
	}
}
