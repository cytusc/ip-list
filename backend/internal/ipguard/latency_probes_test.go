package ipguard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProbeTargetsDeduplicatesAndExcludesBlacklist(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires TEST_DATABASE_URL")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !strings.HasSuffix(db.Config().ConnConfig.Database, "_test") {
		t.Fatal("requires test database")
	}
	if _, err = db.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	token, hash, err := newProbeToken()
	if err != nil {
		t.Fatal(err)
	}
	var id string
	err = db.QueryRow(ctx, "INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text", "targets-"+time.Now().Format("150405.000000000"), hash).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM latency_probes WHERE id=$1", id)
	defer db.Exec(ctx, "DELETE FROM node_ip_pool WHERE protocol IN ('latency/test-a','latency/test-b')")
	defer db.Exec(ctx, "DELETE FROM ip_blacklist WHERE ip='198.18.99.3'")
	_, err = db.Exec(ctx, `INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at) VALUES
 ('latency/test-a','198.18.99.1',true,1,now()),
 ('latency/test-b','198.18.99.1',true,1,now()),
 ('latency/test-a','198.18.99.2',true,1,now()),
 ('latency/test-a','198.18.99.10',true,1,now()),
 ('latency/test-a','198.18.99.3',true,1,now()),
 ('latency/test-a','198.18.99.4',false,0,now());
 INSERT INTO ip_blacklist(ip) VALUES('198.18.99.3')`)
	if err != nil {
		t.Fatal(err)
	}
	attachPoolConfig(t, db, "latency/test-a", "latency/test-b")
	app := &app{db: db}
	req := httptest.NewRequest(http.MethodGet, "/probe-agent/targets", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	app.probeAgentTargets(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("targets: HTTP %d: %s", response.Code, response.Body.String())
	}
	var payload struct {
		IPs []string `json:"ips"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	selected := []string{}
	for _, ip := range payload.IPs {
		if strings.HasPrefix(ip, "198.18.99.") {
			selected = append(selected, ip)
		}
	}
	if !reflect.DeepEqual(selected, []string{"198.18.99.1", "198.18.99.2", "198.18.99.10"}) {
		t.Fatalf("unexpected targets: %v", selected)
	}
	req.Header.Set("Authorization", "Bearer invalid-token")
	denied := httptest.NewRecorder()
	app.probeAgentTargets(denied, req)
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request: HTTP %d", denied.Code)
	}
}

func TestProbeMonitoringStatus(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires TEST_DATABASE_URL")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !strings.HasSuffix(db.Config().ConnConfig.Database, "_test") {
		t.Fatal("requires test database")
	}
	if _, err = db.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	token, hash, err := newProbeToken()
	if err != nil {
		t.Fatal(err)
	}
	var id string
	err = db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash,interval_seconds,last_seen,heartbeat_at)
 VALUES('monitoring-test',$1,3600,now()-interval '2 minutes',now()-interval '2 minutes') RETURNING id::text`, hash).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM latency_probes WHERE id=$1", id)
	defer db.Exec(ctx, "DELETE FROM node_ip_pool WHERE protocol='latency/monitoring-test'")
	_, err = db.Exec(ctx, `INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at) VALUES('latency/monitoring-test','198.18.98.1',true,1,now());`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at) VALUES($1,'198.18.98.1',42,true,now()-interval '1 day')`, id)
	if err != nil {
		t.Fatal(err)
	}
	attachPoolConfig(t, db, "latency/monitoring-test")
	if _, err = db.Exec(ctx, "INSERT INTO available_ip_snapshot(ip) VALUES('198.18.98.1')"); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM available_ip_snapshot WHERE ip='198.18.98.1'")
	a := &app{db: db}
	getStatus := func() latencyProbe {
		t.Helper()
		w := httptest.NewRecorder()
		a.listLatencyProbes(w, httptest.NewRequest("GET", "/latency-probes", nil))
		var probes []latencyProbe
		if w.Code != 200 {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &probes); err != nil {
			t.Fatal(err)
		}
		for _, probe := range probes {
			if probe.ID == id {
				return probe
			}
		}
		t.Fatal("missing probe")
		return latencyProbe{}
	}
	if getStatus().Online {
		t.Fatal("stale heartbeat must be offline despite long interval")
	}
	w := httptest.NewRecorder()
	a.probeAgentHeartbeat(w, httptest.NewRequest("POST", "/probe-agent/heartbeat", nil))
	if w.Code != 401 {
		t.Fatal("heartbeat must require authentication")
	}
	req := httptest.NewRequest("POST", "/probe-agent/heartbeat", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	a.probeAgentHeartbeat(w, req)
	if w.Code != 200 || !getStatus().Online {
		t.Fatalf("fresh heartbeat must be online: %d", w.Code)
	}
	// Simulate an in-flight report on a second connection.
	report, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer report.Rollback(ctx)
	if _, err = report.Exec(ctx, "SELECT id FROM latency_probes WHERE id=$1 FOR NO KEY UPDATE", id); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tag, err := db.Exec(deadline, probeHeartbeatSQL, id)
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("busy fresh probe should skip the write: %v %v", tag, err)
	}
	if err = report.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if tag, err = db.Exec(ctx, probeHeartbeatSQL, id); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("unlocked probe should accept heartbeat: %v %v", tag, err)
	}
	w = httptest.NewRecorder()
	a.availableIPs(w, httptest.NewRequest("GET", "/available-ips", nil))
	if w.Code != 200 {
		t.Fatalf("available IPs: %d %s", w.Code, w.Body.String())
	}
	var ips []availableIP
	if err := json.Unmarshal(w.Body.Bytes(), &ips); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ip := range ips {
		for _, delay := range ip.ProbeDelays {
			if ip.IP == "198.18.98.1" && delay.ProbeID == id {
				found = true
				if !delay.Online || delay.Fresh || delay.DelayMS == nil || *delay.DelayMS != 42 {
					t.Fatalf("online agent with historical data: %+v", delay)
				}
			}
		}
	}
	if !found {
		t.Fatal("missing delay")
	}
	// A recent successful sample is historical once its agent disconnects.
	_, err = db.Exec(ctx, "UPDATE latency_probe_results SET checked_at=now() WHERE probe_id=$1", id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, "UPDATE latency_probes SET last_seen=now()-interval '2 minutes' WHERE id=$1", id)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.availableIPs(w, httptest.NewRequest("GET", "/available-ips", nil))
	if w.Code != 200 {
		t.Fatalf("available IPs: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ips); err != nil {
		t.Fatal(err)
	}
	for _, ip := range ips {
		for _, delay := range ip.ProbeDelays {
			if ip.IP == "198.18.98.1" && delay.ProbeID == id && (delay.Online || !delay.Fresh) {
				t.Fatalf("fresh sample must not imply online: %+v", delay)
			}
		}
	}
	// Legacy agents remain supported until they are upgraded to independent heartbeats.
	_, err = db.Exec(ctx, "UPDATE latency_probes SET heartbeat_at=NULL,last_seen=now()-interval '2 minutes' WHERE id=$1", id)
	if err != nil {
		t.Fatal(err)
	}
	if !getStatus().Online {
		t.Fatal("legacy interval-based status changed")
	}
	// List history covers 17 calendar minutes plus the current minute, including failures.
	_, err = db.Exec(ctx, `INSERT INTO latency_probe_results(probe_id,ip,delay_ms,success,checked_at)
 SELECT $1,'198.18.98.1',i,i%2=0,now()-make_interval(secs=>i*60) FROM generate_series(1,20) AS i`, id)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.availableIPs(w, httptest.NewRequest("GET", "/available-ips", nil))
	if w.Code != 200 {
		t.Fatalf("history: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ips); err != nil {
		t.Fatal(err)
	}
	for _, ip := range ips {
		for _, delay := range ip.ProbeDelays {
			if ip.IP != "198.18.98.1" || delay.ProbeID != id {
				continue
			}
			if len(delay.Samples) != 18 || delay.Samples[0].DelayMS != 17 || delay.Samples[0].Success || delay.Samples[17].DelayMS != 42 || delay.WindowEnd.IsZero() {
				t.Fatalf("unexpected compact history: %+v", delay.Samples)
			}
			for i := 1; i < len(delay.Samples); i++ {
				if delay.Samples[i].CheckedAt.Before(delay.Samples[i-1].CheckedAt) {
					t.Fatal("history must be oldest first")
				}
			}
		}
	}
}

func TestTCPProbeModeAndHistoryIsolation(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires TEST_DATABASE_URL")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !strings.HasSuffix(db.Config().ConnConfig.Database, "_test") {
		t.Fatal("requires test database")
	}
	if _, err = db.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	token, hash, err := newProbeToken()
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = db.QueryRow(ctx, `INSERT INTO latency_probes(name,token_hash,mode,tcp_port) VALUES($1,$2,'tcp',443) RETURNING id::text`, "tcp-"+time.Now().Format("150405.000000000"), hash).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM latency_probes WHERE id=$1", id)
	_, err = db.Exec(ctx, `INSERT INTO node_ip_pool(protocol,ip,available,delay_ms,checked_at) VALUES('latency/tcp-test','198.18.98.1',true,1,now())`)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM node_ip_pool WHERE protocol='latency/tcp-test'")
	attachPoolConfig(t, db, "latency/tcp-test")
	if _, err = db.Exec(ctx, "INSERT INTO available_ip_snapshot(ip) VALUES('198.18.98.1')"); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(ctx, "DELETE FROM available_ip_snapshot WHERE ip='198.18.98.1'")
	app := &app{db: db}
	request := func(method, path, body string, handler http.HandlerFunc, capability bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if capability {
			r.Header.Set("X-Probe-Features", "tcp-ping-v1")
		}
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	if w := request("GET", "/targets", "", app.probeAgentTargets, false); w.Code != 409 {
		t.Fatalf("old agent: %d %s", w.Code, w.Body.String())
	}
	if w := request("GET", "/targets", "", app.probeAgentTargets, true); w.Code != 200 || !strings.Contains(w.Body.String(), `"mode":"tcp"`) {
		t.Fatalf("tcp config: %d %s", w.Code, w.Body.String())
	}
	samples := `"results":[{"ip":"198.18.98.1","delay_ms":58.5,"success":true}]`
	for _, metadata := range []string{"", `"mode":"tcp","tcp_port":80,`} {
		if w := request("POST", "/results", "{"+metadata+samples+"}", app.reportProbeResults, true); w.Code != 409 {
			t.Fatalf("mismatched report: %d %s", w.Code, w.Body.String())
		}
	}
	checkedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	batch := `{"mode":"tcp","tcp_port":443,"batch_id":"TESTID01234567890123456789",` + strings.Replace(samples, `"success":true`, `"success":true,"checked_at":"`+checkedAt.Format(time.RFC3339Nano)+`"`, 1) + `}`
	if w := request("POST", "/results", batch, app.reportProbeResults, true); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved":1`) {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/results", batch, app.reportProbeResults, true); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved":0`) {
		t.Fatalf("replay: %d %s", w.Code, w.Body.String())
	}
	_, err = db.Exec(ctx, `INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at) VALUES($1,'198.18.98.1','icmp',0,1,true,now()),($1,'198.18.98.1','tcp',80,2,true,now())`, id)
	if err != nil {
		t.Fatal(err)
	}
	w := request("GET", "/history?ip=198.18.98.1", "", app.latencyProbeHistory, false)
	var history []latencyProbeResult
	if w.Code != 200 {
		t.Fatalf("history: %d %s", w.Code, w.Body.String())
	}
	json.Unmarshal(w.Body.Bytes(), &history)
	if len(history) != 1 || history[0].DelayMS != 58.5 || !history[0].CheckedAt.Equal(checkedAt) {
		t.Fatalf("mixed history: %+v", history)
	}
	w = request("GET", "/available-ips", "", app.availableIPs, false)
	if w.Code != 200 {
		t.Fatalf("available: %d %s", w.Code, w.Body.String())
	}
	var ips []availableIP
	json.Unmarshal(w.Body.Bytes(), &ips)
	found := false
	for _, ip := range ips {
		if ip.IP == "198.18.98.1" {
			for _, p := range ip.ProbeDelays {
				if p.ProbeID == id {
					found = true
					if p.Mode != "tcp" || p.TCPPort != 443 || p.DelayMS == nil || *p.DelayMS != 58.5 || len(p.Samples) != 1 {
						t.Fatalf("mixed latest: %+v", p)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("missing TCP probe")
	}
	// Tied timestamps must prefer the last inserted sample, including failures.
	// An expired row with a greater ID must not displace the latest measurement.
	_, err = db.Exec(ctx, `INSERT INTO latency_probe_results(probe_id,ip,mode,tcp_port,delay_ms,success,checked_at) VALUES
 ($1,'198.18.98.1','tcp',443,70,true,now()+interval '1 second'),
 ($1,'198.18.98.1','tcp',443,0,false,now()+interval '1 second'),
 ($1,'198.18.98.1','tcp',443,99,true,now()-interval '31 days')`, id)
	if err != nil {
		t.Fatal(err)
	}
	w = request("GET", "/available-ips", "", app.availableIPs, false)
	if w.Code != 200 {
		t.Fatalf("latest tie: %d %s", w.Code, w.Body.String())
	}
	if err = json.Unmarshal(w.Body.Bytes(), &ips); err != nil {
		t.Fatal(err)
	}
	found = false
	for _, ip := range ips {
		if ip.IP != "198.18.98.1" {
			continue
		}
		for _, p := range ip.ProbeDelays {
			if p.ProbeID == id {
				found = true
				if p.Success == nil || *p.Success || p.DelayMS == nil || *p.DelayMS != 0 {
					t.Fatalf("latest failure lost to older success: %+v", p)
				}
			}
		}
	}
	if !found {
		t.Fatal("missing latest failure")
	}
}

func TestProbeReportsMaintainT1Membership(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	const ip = "198.18.99.7"
	if _, err := a.db.Exec(ctx, `INSERT INTO cf_ip_pool(ip,available,delay_ms,http_status,checked_at)
 VALUES($1,true,20,200,now())`, ip); err != nil {
		t.Fatal(err)
	}
	var ids, tokens [2]string
	for n, key := range []string{"PING_TIER_PRIMARY_PROBE_ID", "PING_TIER_SECONDARY_PROBE_ID"} {
		token, hash, err := newProbeToken()
		if err != nil {
			t.Fatal(err)
		}
		tokens[n] = token
		if err = a.db.QueryRow(ctx, "INSERT INTO latency_probes(name,token_hash) VALUES($1,$2) RETURNING id::text", key, hash).Scan(&ids[n]); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, ids[n])
	}
	start := time.Now().UTC().Add(-30 * time.Second)
	report := func(probe, second, delay int, success bool) {
		t.Helper()
		at := start.Add(time.Duration(second) * time.Second).Format(time.RFC3339Nano)
		body := fmt.Sprintf(`{"results":[{"ip":%q,"delay_ms":%d,"success":%t,"checked_at":%q}]}`, ip, delay, success, at)
		r := httptest.NewRequest(http.MethodPost, "/probe-agent/results", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tokens[probe])
		w := httptest.NewRecorder()
		a.reportProbeResults(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"saved":1`) {
			t.Fatalf("probe %d at %d: HTTP %d %s", probe, second, w.Code, w.Body.String())
		}
	}
	member := func(want bool) {
		t.Helper()
		var got bool
		if err := a.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM latency_probe_t1_members
 WHERE ip=$1 AND unicom_id=$2 AND telecom_id=$3)`, ip, ids[0], ids[1]).Scan(&got); err != nil || got != want {
			t.Fatalf("membership = %v, want %v (error %v)", got, want, err)
		}
	}

	report(0, 1, 40, true)
	member(false)
	report(1, 1, 40, true)
	member(true)
	report(0, 2, 450, true)
	report(1, 2, 0, false)
	member(true)
	if _, err := a.db.Exec(ctx, "UPDATE latency_probes SET last_seen=now()-interval '1 day'"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, refreshPingT1SQL, ids[0], ids[1], []string{ip}, pingUSRegions); err != nil {
		t.Fatal(err)
	}
	member(true)
	report(0, 3, 0, false) // Other probe is offline.
	member(true)
	report(1, 3, 0, false)
	report(0, 2, 40, true) // Late success must not undo the newer failure.
	member(false)
	report(1, 4, 40, true)
	member(false)
	report(0, 4, 40, true)
	member(true)
}

func TestProbeMeasurementValidation(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		port  int
		valid bool
	}{{"tcp", 443, true}, {"icmp", 443, true}, {"", 0, true}, {"udp", 443, false}, {"tcp", 65536, false}, {"tcp", -1, false}} {
		input := latencyProbeInput{Name: "test", Mode: tc.mode, TCPPort: tc.port, IntervalSeconds: 60, TimeoutMS: 1000, Concurrency: 10}
		if got := len(validProbeInput(&input, false)) == 0; got != tc.valid {
			t.Errorf("%s:%d valid=%v", tc.mode, tc.port, got)
		}
	}
}
