package ipguard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCloudSpeedProbeOnlyUsesBoundISPIdentities(t *testing.T) {
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", "unicom")
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", "telecom")
	t.Setenv("PROBE_CLOUD_SPEED_ONLY", "0")
	if cloudSpeedProbe("unicom") {
		t.Fatal("must be opt-in")
	}
	t.Setenv("PROBE_CLOUD_SPEED_ONLY", "1")
	if !cloudSpeedProbe("unicom") || cloudSpeedProbe("telecom") || cloudSpeedProbe("cloud") {
		t.Fatal("must select only the primary home identity")
	}
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", "unicom")
	if cloudSpeedProbe("unicom") {
		t.Fatal("line IDs must be different")
	}
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", "")
	if cloudSpeedProbe("unicom") {
		t.Fatal("both line IDs are required")
	}
}

func TestCloudSpeedProbeTargetsAndIngest(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	const telecom = "isolated-cloud-speed-telecom-token"
	const unicom = "isolated-cloud-speed-unicom-token"
	register := func(token string, interval int) string {
		t.Helper()
		var id string
		if err := a.db.QueryRow(ctx, "INSERT INTO latency_probes(name,token_hash,interval_seconds) VALUES($1,$2,$3) RETURNING id::text", token, probeTokenHash(token), interval).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	unicomID := register(unicom, 60)
	t.Setenv("PING_TIER_PRIMARY_PROBE_ID", unicomID)
	t.Setenv("PING_TIER_SECONDARY_PROBE_ID", register(telecom, 1800))
	t.Setenv("PROBE_CLOUD_SPEED_ONLY", "1")
	if _, err := a.db.Exec(ctx, `INSERT INTO available_ip_snapshot(ip) SELECT inet '198.18.92.0'+i FROM generate_series(1,8) i;
INSERT INTO ip_blacklist(ip) VALUES ('198.18.92.7');
INSERT INTO available_ip_speed_tests(ip,measurement_engine,success,checked_at,speed_mib_s) VALUES
('198.18.92.1','sing-box',true,now(),5000001.0/1048576),
('198.18.92.2','sing-box',true,now(),5000000.0/1048576),
('198.18.92.3','sing-box',true,now(),4999999.0/1048576),
('198.18.92.4','legacy',true,now(),50),
('198.18.92.5','sing-box',false,now(),50),
('198.18.92.6','sing-box',true,now()-interval '7 hours',50),
('198.18.92.7','sing-box',true,now(),50),
('198.18.92.8','sing-box',true,now(),'NaN'::float8),
('198.18.92.9','sing-box',true,now(),50);`); err != nil {
		t.Fatal(err)
	}
	verifyPreferredPool(t, a)
	hit := func(method, url, token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Probe-Features", "tcp-ping-v1,website-https-v1")
		res := httptest.NewRecorder()
		a.InternalHandler().ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("HTTP %d, want %d: %s", res.Code, status, res.Body.String())
		}
		return res
	}
	hit(http.MethodGet, "/probe-agent/targets", unicom, "", http.StatusConflict)
	if _, err := a.db.Exec(ctx, "UPDATE latency_probes SET interval_seconds=1800 WHERE id::text=$1", unicomID); err != nil {
		t.Fatal(err)
	}
	res := hit(http.MethodGet, "/probe-agent/targets", unicom, "", http.StatusOK)
	var task struct {
		IPs      []string `json:"ips"`
		Interval int      `json:"interval_seconds"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if task.Interval != 1800 || !reflect.DeepEqual(task.IPs, []string{"198.18.92.1"}) {
		t.Fatalf("unexpected task: %s", res.Body.String())
	}
	// The local telecom probe must keep the ordinary latency pool instead of
	// inheriting the retired home probe's cloud-speed-only restriction.
	res = hit(http.MethodGet, "/probe-agent/targets", telecom, "", http.StatusOK)
	if !strings.Contains(res.Body.String(), "198.18.92.2") {
		t.Fatalf("telecom probe lost ordinary targets: %s", res.Body.String())
	}
	now := time.Now().UTC()
	body, err := json.Marshal(map[string]any{"results": []latencyProbeReport{
		{IP: "198.18.92.1", CheckedAt: now, Success: true, DelayMS: 12},
		{IP: "198.18.92.2", CheckedAt: now, Success: true, DelayMS: 14},
	}})
	if err != nil {
		t.Fatal(err)
	}
	res = hit(http.MethodPost, "/probe-agent/results", unicom, string(body), http.StatusOK)
	if strings.TrimSpace(res.Body.String()) != `{"saved":1}` {
		t.Fatalf("unexpected ingest: %s", res.Body.String())
	}
}
