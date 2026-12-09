package ipguard

import (
	"context"
	"encoding/json"
	"testing"
)

func TestDNSFailedRunPreservesLastRecordSnapshot(t *testing.T) {
	a := paginationApp(t)
	ctx := context.Background()
	t.Setenv("HUAWEICLOUD_SDK_AK", "")
	config, err := json.Marshal(dnsTestConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, `UPDATE dns_settings SET config=$1,requested='sync'`, string(config)); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, `INSERT INTO dns_sync_runs(started_at,report) VALUES
 (now(),'{"mode":"sync","records":[{"current":["8.8.8.8"]}]}')`); err != nil {
		t.Fatal(err)
	}
	a.runDNSOnce(ctx)
	var failed bool
	if err = a.db.QueryRow(ctx, `SELECT COALESCE(report->>'error','')<>'' FROM dns_sync_runs ORDER BY id DESC LIMIT 1`).Scan(&failed); err != nil || !failed {
		t.Fatalf("expected failed sync: failed=%t err=%v", failed, err)
	}
	var retained int
	if err = a.db.QueryRow(ctx, `SELECT count(*) FROM dns_sync_runs
 WHERE jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0`).Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("failed sync discarded record snapshot: count=%d err=%v", retained, err)
	}
	if _, err = a.db.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	if err = a.db.QueryRow(ctx, `SELECT count(*) FROM dns_sync_runs
 WHERE jsonb_array_length(COALESCE(report->'records','[]'::jsonb))>0`).Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("migration discarded record snapshot: count=%d err=%v", retained, err)
	}
}

func TestDNSHistoryReportKeepsOnlyAppliedRecords(t *testing.T) {
	records := []dnsPlanRecord{{Name: "jp.reiiv.com", Type: "A", Desired: []string{"192.0.2.1"}}}
	candidates := []dnsCandidate{{IP: "192.0.2.1", State: "healthy"}}
	sync := dnsHistoryReport(dnsReport{Mode: "sync", Records: records, Candidates: candidates})
	if len(sync.Records) != 1 || sync.Candidates != nil {
		t.Fatalf("sync history=%+v", sync)
	}
	preview := dnsHistoryReport(dnsReport{Mode: "preview", Records: records, Candidates: candidates})
	if preview.Records != nil || preview.Candidates != nil {
		t.Fatalf("preview history=%+v", preview)
	}
}
